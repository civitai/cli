package civitai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/civitai/cli/internal/redact"
	"github.com/civitai/cli/internal/saferune"
)

// Reader is the read surface of the public Civitai REST API (`/api/v1/**`).
//
// These are all public GET endpoints: they accept the CLI's bearer token when
// one is configured (a personal API key or an OAuth device-login access token,
// refreshed transparently on a 401) but also work fully anonymously, since the
// public read routes do not enforce scope. Build the Client with an empty token
// (civitai.New(base, "")) to force anonymous requests.
type Reader interface {
	SearchModels(ctx context.Context, q url.Values) (*ModelSearchResult, error)
	GetModel(ctx context.Context, id string) (*ModelDetail, []byte, error)
	GetModelVersion(ctx context.Context, id string) (*ModelVersionDetail, []byte, error)
	GetModelVersionByHash(ctx context.Context, hash string) (*ModelVersionDetail, []byte, error)
	GetModelVersionsByHashes(ctx context.Context, hashes []string) ([]HashMatch, error)
	SearchImages(ctx context.Context, q url.Values) (*ImageSearchResult, error)
	SearchTags(ctx context.Context, q url.Values) (*TagSearchResult, error)
	SearchCreators(ctx context.Context, q url.Values) (*CreatorSearchResult, error)
	SearchUsers(ctx context.Context, q url.Values) (*UserSearchResult, error)
	SearchArticles(ctx context.Context, q url.Values) (*ArticleSearchResult, error)
	GetArticle(ctx context.Context, id string) (*ArticleDetail, []byte, error)
	SearchCollections(ctx context.Context, q url.Values) (*CollectionSearchResult, error)
	GetCollection(ctx context.Context, id string) (*CollectionDetail, []byte, error)
	SearchApps(ctx context.Context, q url.Values) (*AppSearchResult, error)
	GetApp(ctx context.Context, slug string) (*AppDetail, []byte, error)
}

// Metadata is the pagination envelope the list endpoints return under
// `metadata`. Not every endpoint sets every field: the cursor-paged feeds
// (models/images) set nextCursor/nextPage (+ currentPage/pageSize when
// page-paged), while the tRPC-backed lists (tags/creators) set the classic
// totalItems/currentPage/pageSize/totalPages + nextPage/prevPage.
//
// nextCursor is left as RawMessage because the server emits it as a string, a
// number, or a date depending on the endpoint's sort key; CursorString renders
// it as a plain string for the user to feed back via --cursor.
type Metadata struct {
	NextCursor  json.RawMessage `json:"nextCursor,omitempty"`
	NextPage    string          `json:"nextPage,omitempty"`
	PrevPage    string          `json:"prevPage,omitempty"`
	CurrentPage *int            `json:"currentPage,omitempty"`
	PageSize    *int            `json:"pageSize,omitempty"`
	TotalItems  *int            `json:"totalItems,omitempty"`
	TotalPages  *int            `json:"totalPages,omitempty"`
	// HasMore is sent by creators when filtered by query, where the totals are
	// only lower bounds. When present it decides whether a next page exists.
	HasMore *bool `json:"hasMore,omitempty"`
}

// CursorString renders nextCursor as a bare string (unquoting a JSON string
// value) for display + re-use via --cursor. Returns "" when there is no cursor.
func (m Metadata) CursorString() string {
	raw := strings.TrimSpace(string(m.NextCursor))
	if raw == "" || raw == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(m.NextCursor, &s); err == nil {
		return s
	}
	return raw
}

// getRaw performs a public GET against path with the query q, returning the
// status code and raw body. The token (if any) is attached by authedDoHdr and a
// non-empty token is refreshed once on a 401; an empty token sends no
// Authorization header (anonymous). Transient failures (429/502/503/504 and
// transient network errors) are retried with bounded backoff via getWithRetry —
// this is an idempotent read, safe to replay. A non-2xx status is turned into a
// clear error by the caller via readError.
func (c *Client) getRaw(ctx context.Context, path string, q url.Values) (int, []byte, error) {
	return c.getRawAt(ctx, c.BaseURL+path, path, q)
}

// getRawAt is getRaw against an absolute URL; path names the route in errors.
// It exists for a service whose endpoint is resolved rather than BaseURL-
// relative (the app catalog, apps.go).
func (c *Client) getRawAt(ctx context.Context, full, path string, q url.Values) (int, []byte, error) {
	if enc := q.Encode(); enc != "" {
		full += "?" + enc
	}
	build := func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	}
	return c.getWithRetry(ctx, path, build)
}

// getInto GETs path+q, and on a 2xx unmarshals the body into out (when non-nil)
// and returns the body (for --json). A non-2xx returns a readError.
//
// Raw C0 control characters (0x00–0x1F) inside string literals — which violate
// strict RFC 8259 JSON syntax but are intermittently emitted by the Civitai API
// inside prompt/description strings (civitai/cli#525) — are repaired by
// EscapeJSONStringControlChars so typed decode succeeds. The returned bytes are
// then the REPAIRED body, not the wire body — which is why every result type
// with a `Raw []byte` field disclaims byte identity in its doc comment. That is
// a cross-reference, so it is asserted rather than asked for:
// TestRawDocCommentsDisclaimByteIdentity is a bidirectional ledger of those
// types and requires the disclaimer on each. It was written because this
// sentence pointed at eight referents and only two of them said it.
//
// 🔴 THE REPAIR IS A RETRY ON THE DECODE, NOT A PRE-PASS OVER EVERY BODY, AND
// THE ORDER IS LOAD-BEARING IN THREE WAYS.
//
//  1. COST. The first cut ran `json.Valid(raw)` over every successful body
//     before unmarshalling it — a second full scan of bytes Unmarshal is about
//     to walk anyway, on the happy path of an importable SDK rather than a
//     one-shot CLI. The load-bearing half of that is STRUCTURAL, not measured:
//     unmarshal-first does no extra work at all on a body that decodes, which
//     is every body but the broken ones. The size of what was removed is one
//     host's measurement and is quoted as such — a synthetic 1.50 MB /
//     2185-item models page, go1.25, `-benchtime 300x -count=5`: json.Valid
//     4.9–6.4 ms against json.Unmarshal 12.9–26.4 ms, so roughly a quarter to
//     a half again on top of the decode. Do not treat that ratio as portable;
//     the benchmark was scratch and is not in the tree.
//  2. THE SNIPPET. `snippet(raw)` below is the only thing the user is shown
//     when decode fails, and the pre-pass reassigned `raw` to the repaired
//     bytes BEFORE it ran — so a body the server sent with a literal CR was
//     reported as `Pony\rModel`, two printable characters, and README's
//     "the text after the colon is the server's own body" was false. Here the
//     reassignment happens only on the branch that succeeded, so the failure
//     message still quotes what arrived.
//  3. THE UNREPAIRABLE CASE. A body that is invalid for a reason the sanitizer
//     cannot fix (a trailing comma, a truncated object) must reach the same
//     error as before, with the ORIGINAL bytes in the snippet. That path is
//     pinned by TestGetIntoUnrepairableBodyReportsTheOriginalBytes.
//
// out is non-nil at every call site today; a nil out therefore performs no
// decode and no repair, and returns the wire bytes unchanged.
func (c *Client) getInto(ctx context.Context, path string, q url.Values, out any) ([]byte, error) {
	status, raw, err := c.getRaw(ctx, path, q)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, readError(status, raw)
	}
	return decodeBody(path, status, raw, out)
}

// decodeBody is the shared 2xx-body decode for getInto and postInto: it
// unmarshals raw into out (when non-nil) and returns the bytes that decoded.
//
// 🔴 IT IS ONE FUNCTION BECAUSE THE TWO CALLERS MUST NOT ANSWER THIS
// DIFFERENTLY. postInto's doc comment enumerates what it mirrors from getInto
// (status classification, body cap, retry/backoff) and the control-byte repair
// was, for one release, a fourth axis on which it silently did NOT — a
// divergence no test could see because HashMatch carries no free text today.
// Sharing the body makes the enumeration true by construction instead of by
// prose. Both call sites are pinned by TestDecodeBodyIsSharedByGetIntoAndPostInto.
func decodeBody(path string, status int, raw []byte, out any) ([]byte, error) {
	if out == nil {
		return raw, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		fixed := EscapeJSONStringControlChars(raw)
		if json.Unmarshal(fixed, out) != nil {
			return nil, tag(ErrUnreadableResponse,
				fmt.Errorf("unexpected response from %s (status %d): %s", path, status, snippet(raw)))
		}
		return fixed, nil
	}
	return raw, nil
}

// EscapeJSONStringControlChars walks raw JSON bytes tracking in-string state
// (respecting \\ and \") and replaces any raw C0 control byte (0x00–0x1F) that
// appears INSIDE a string literal with its valid JSON escape (\b \f \n \r \t or
// \u00xx). Control bytes outside strings (structural whitespace) and everything
// already escaped are left byte-for-byte unchanged, so valid input round-trips
// identically. This does not attempt to repair other kinds of malformed JSON;
// callers should verify the result with json.Valid, or by decoding it, before
// relying on it.
//
// This is the ONE case in which a result type's Raw field is not the server's
// own bytes. getInto applies this repair when — and only when — the wire body
// fails to decode, so a body that decodes is passed through untouched, and a
// body that does not is replaced by the repaired one that did.
func EscapeJSONStringControlChars(raw []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	inString := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case !inString:
			out.WriteByte(c)
			if c == '"' {
				inString = true
			}
		case escaped:
			// Previous byte was a backslash; this byte is the escape's payload
			// (", \\, /, b, f, n, r, t, or the u of a \uXXXX). Emit verbatim.
			out.WriteByte(c)
			escaped = false
		case c == '\\':
			out.WriteByte(c)
			escaped = true
		case c == '"':
			out.WriteByte(c)
			inString = false
		case c < 0x20:
			// Raw control character inside a string literal — invalid JSON.
			// Rewrite it as the shortest valid escape.
			switch c {
			case '\b':
				out.WriteString(`\b`)
			case '\f':
				out.WriteString(`\f`)
			case '\n':
				out.WriteString(`\n`)
			case '\r':
				out.WriteString(`\r`)
			case '\t':
				out.WriteString(`\t`)
			default:
				fmt.Fprintf(&out, `\u%04x`, c)
			}
		default:
			out.WriteByte(c)
		}
	}
	return out.Bytes()
}

// readError turns a non-2xx read response into a clear, actionable error,
// surfacing the API's own error field ({"error": ...} or {"message": ...})
// rather than a Go struct dump.
//
// 🔴 A BODY WITH NEITHER FIELD IS NEVER DISPLAYED RAW. It goes through
// redact.CredentialRouteText: shown only when it is single-line plain text with
// no token shape (redact.ServerText), otherwise reported by its size. The old
// fallback displayed the raw body — cut and control-stripped by snippet, but
// unredacted — so an edge 502 HTML page was printed as markup and a plain-text
// body holding a 32-hex API key put the key on stderr. Same class as
// civitai/cli#959 (appapi) and #960 (genapi). Pinned by
// TestReadErrorFallbackRedactsTheDisplayedBody.
//
// An `error`/`message` field (and the 400 arm's badRequestDetail) is shown
// after snippet's strip and bound unless it holds a token shape
// (redact.HasTokenShape), in which case only the body's size is shown. Pinned by
// TestReadErrorRedactsATokenShapedMessageField; the positive control is
// TestReadErrorShowsMessageFieldsAndPlainText. The classifier still reads the
// raw field or body — see classifyMsg below.
func readError(status int, raw []byte) (err error) {
	// The classification sentinel attached to the returned error, without
	// changing its user-visible message. Normally derived purely from the HTTP
	// status (401/404/429/503…), but the 429 branch may override `kind` for a
	// deep-paging cap (see below) — a structural, non-retryable rejection that
	// masquerades as a 429.
	kind := statusKind(status)
	defer func() { err = tag(kind, err) }()
	msg := strings.TrimSpace(string(raw))
	fromField := false
	var wrapped struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &wrapped) == nil {
		if len(wrapped.Error) > 0 {
			// error may be a string or a nested object (zod issue list).
			var s string
			if json.Unmarshal(wrapped.Error, &s) == nil && s != "" {
				msg = s
			} else {
				msg = strings.TrimSpace(string(wrapped.Error))
			}
			fromField = true
		} else if wrapped.Message != "" {
			msg = wrapped.Message
			fromField = true
		}
	}
	// 🔴 THE CLASSIFIER READS classifyMsg; ONLY THE DISPLAY READS msg. snippet()
	// removes runes (internal/saferune) and bounds length, and BOTH of those can
	// change which substrings a matcher finds — a strip can JOIN two words into a
	// phrase the server never sent, and the 500-byte bound can cut one in half.
	// isDeepPagingCap is the one place in this package where the text of an error
	// decides a published exit code (item 7), so it is asked about what arrived,
	// never about what will be printed. Pinned by
	// TestDeepPagingCapClassifiesOnTheWireMessageNotTheStrippedOne.
	//
	// classifyWindow bounds what the classifier scans; it is NOT the display
	// budget and the two numbers are deliberately separate. See its doc comment.
	//
	// 🔴 classifyMsg is taken from msg BEFORE the redact below, so the classifier
	// still scans the RAW body or field while the display shows only what the
	// redact allows. Pinned by TestDeepPagingCapStillReadsTheRawBody.
	//
	// With no field the display is redact.CredentialRouteText. A field is shown
	// unless it holds a token shape (redact.HasTokenShape: a 32-hex API key, a
	// 40+ run, a JWT), in which case only the body's size is shown, as
	// CredentialRouteMessage does. Only the token-shape rules apply to a field,
	// not all of ServerText: snippet strips control runes itself, and a nested
	// `error` object is still shown. The check reads BOTH the displayed text —
	// snippet's strip can join two short runs into a key
	// (TestReadErrorRedactsATokenShapedMessageField) — and the raw field, which
	// still holds a key that snippet's 500-byte cut would shorten. ACCEPTED
	// RESIDUAL: a key split by an invisible rune AND straddling byte 500 shows its
	// first <32 characters.
	classifyMsg := classifyWindow(msg)
	if !fromField {
		msg = redact.CredentialRouteText(raw)
	} else if redact.HasTokenShape(snippet([]byte(msg))) || redact.HasTokenShape(msg) {
		msg = redact.WithheldBody(raw)
	}
	msg = snippet([]byte(msg))
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("unauthorized (401): %s — your token may be expired; run `civitai login` (these endpoints also work without a token)", msg)
	case http.StatusBadRequest:
		// A 400 is the server rejecting a bad flag value / query parameter (e.g.
		// an invalid enum caught by zod). Surface a CONCISE, actionable message —
		// naming the offending field/value when the body is a ZodError — instead
		// of dumping the raw ZodError JSON blob at the user.
		// badRequestDetail shows a FIELD too (a zod issue, `error`, `message`), so
		// it gets the same token-shape rule as the other arms.
		if d, full := badRequestDetail(raw); d != "" {
			if redact.HasTokenShape(d) || redact.HasTokenShape(full) {
				d = redact.WithheldBody(raw)
			}
			return fmt.Errorf("invalid request parameter (400): %s", d)
		}
		return errors.New("invalid request parameter (400)")
	case http.StatusNotFound:
		return fmt.Errorf("not found (404): %s", msg)
	case http.StatusTooManyRequests:
		// A genuine 429 is throttling: transient, safe to back off and retry.
		// But the API also returns 429 for a PERMANENT deep-paging cap — a
		// `--page`/`--limit` product past the fixed offset ceiling (page*limit >
		// 1000). That request is structurally doomed: retrying the same page
		// loops forever. Detect the cap by its message and reclassify it as a
		// usage error (ErrBadRequest → exit 2) so a scripter's generic 429
		// backoff-and-retry loop doesn't spin on it, while a real throttle 429
		// stays ErrRateLimited (exit 6). The visible message is unchanged.
		if isDeepPagingCap(classifyMsg) {
			kind = ErrBadRequest
		}
		return fmt.Errorf("rate limited (429): %s — for deep paging use --cursor instead of --page", msg)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("service unavailable (503): %s — the search backend is briefly overloaded; retry shortly", msg)
	default:
		return fmt.Errorf("server returned %d: %s", status, msg)
	}
}

// isDeepPagingCap reports whether a 429 error message is really the API's
// PERMANENT deep-paging cap (page*limit past the fixed offset ceiling) rather
// than transient throttling. The server phrases the cap as e.g. "You've
// requested too many pages, please use cursors instead"; a genuine throttle
// 429 carries none of these phrases. The match is deliberately narrow so a real
// rate-limit 429 is never misclassified as a usage error.
//
// 🔴 msg MUST NOT BE snippet()'s OUTPUT. "Narrow" is a claim about what the
// SERVER sent, and snippet applies TWO transformations that pull in OPPOSITE
// directions — so "any transformation can only widen the match" is false, and
// this comment said it until round 4. Both are wrong here:
//
//   - the STRIP can only WIDEN. It removes Default_Ignorable runes, so one
//     U+00AD inside "many" in a proxy's throttle message is enough to synthesise
//     "too many pages" out of bytes the server never sent: exit 6 → 2.
//   - the 500-byte BOUND can only NARROW. A genuine cap message whose phrase
//     sits past the display budget stops matching: exit 2 → 6, and a scripter's
//     backoff loop spins on a structurally doomed request.
//
// What this function is given is the message readError extracted from the wire
// body, bounded by classifyWindow — a budget that is NOT snippet's and exists
// only to cap the scan. See readError's comment at the classifyMsg assignment.
func isDeepPagingCap(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "too many pages") ||
		strings.Contains(m, "use cursors") ||
		strings.Contains(m, "deep paging")
}

// maxClassifyMessage bounds how many bytes of a server-supplied error message
// may be SCANNED to pick a classification. It is deliberately a different budget
// from snippet's 500-byte DISPLAY bound: conflating them is what round 3 fixed
// in the other direction (a display budget silently deciding an exit code).
//
// 🔴 WHY A BOUND EXISTS AT ALL. readError's `msg` is the server's `error`/
// `message` field when the body is JSON and carries one — but when a 429 body is
// not JSON, or is JSON without either key, `msg` is the ENTIRE body, capped only
// by maxResponseBody (64 MiB). Classifying pre-snippet removed the 500-byte
// bound the matcher used to inherit, so without this the ToLower copy and the
// three Contains scans run over whatever arrived.
//
// 🔴 IT IS A SEMANTIC BOUND, NOT RESOURCE CONTAINMENT, AND THIS COMMENT CLAIMED
// THE SECOND. What it decides is which bytes may move a published exit code: a
// cap phrase past 8 KiB no longer reclassifies a 429 from exit 6 to exit 2. That
// is the consequence stated below and pinned by
// TestDeepPagingCapClassificationIsBounded.
//
// It does NOT bound this function's footprint, because readError's display
// step — snippet([]byte(msg)), after the redaction below it — converts the whole message and
// hands every byte of it to saferune.Strip, unconditionally and regardless of
// this constant, on top of the string(raw) copy readError already made at entry.
// Measured on this tree (go1.25.14, linux/amd64, `-bench -benchtime=20x
// -count=3`, non-JSON 429 body): allocation is ~2x the body WITH the bound in
// place — 67.1 MB/op for 32 MiB, 2.11 MB/op for 1 MiB.
//
// What it does bound is exactly ONE allocation: strings.ToLower(msg) in
// isDeepPagingCap, which otherwise copies the whole message. Deleting
// classifyWindow moved that same benchmark to 100.7 MB/op at 32 MiB and
// 3.15 MB/op at 1 MiB — one extra full-body copy, ~3x rather than ~2x. That
// difference is invisible to an all-lowercase ASCII fixture, because ToLower
// returns its input and allocates nothing when there is nothing to fold; the
// numbers above come from an all-uppercase body. NO WALL-TIME CLAIM IS MADE: the
// direction was not even consistent across the four size/case pairs measured.
//
// 🔴 THE NUMBER IS GENEROUS, NOT DERIVED, AND IS STATED AS SUCH. The only cap
// wording this repo records is the ~60-byte one in isDeepPagingCap's doc comment
// above — which is that comment's claim, not a fresh measurement of the API. No
// measurement here pins a largest LEGITIMATE 429 message, and none of the
// proxy/CDN/captive-portal 429s readError also handles has been sampled for
// length at all. 8 KiB is ~130x that recorded wording and ~16x the display
// budget: large enough that no plausible cap message is cut. That is the whole
// justification — no false positive was ever demonstrated, and the 8192 is a
// round number chosen above every message length anyone here has written down.
//
// The visible consequence: a 429 whose cap phrase sits past 8 KiB is NOT
// reclassified and keeps exit 6. Pinned by
// TestDeepPagingCapClassificationIsBounded.
const maxClassifyMessage = 8 << 10 // 8 KiB

// classifyWindow returns the prefix of msg that a classifier may scan. It
// truncates by BYTE and may therefore split a multi-byte rune — which is
// harmless HERE, and is not the same as snippet's byte bound: this result feeds
// a substring match and is never printed, so invalid UTF-8 at the cut cannot
// reach a terminal. It can, in principle, split one of the matched phrases; that
// is the same truncation effect the bound exists to accept, at 8 KiB instead of
// 500 bytes.
func classifyWindow(msg string) string {
	if len(msg) > maxClassifyMessage {
		return msg[:maxClassifyMessage]
	}
	return msg
}

// badRequestDetail extracts a concise, human-readable detail from a 400 response
// body. The Civitai API rejects a bad query parameter with a zod validation
// error whose body is either `{"error":{"name":"ZodError","message":"<JSON
// array of issues>"}}` or `{"error":[<issues>]}`; a simpler handler may return
// `{"error":"..."}` or `{"message":"..."}`. It returns the first issue as
// `field — message` (or just the message when there is no field path), or the
// plain string body, or "" when nothing usable can be parsed. shown is that text
// through snippet, for display; full is the same text before snippet's strip and
// 500-byte cut, so readError's token-shape check can see a key the cut would
// shorten below 32 characters.
func badRequestDetail(raw []byte) (shown, full string) {
	var wrapped struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &wrapped) != nil {
		return "", ""
	}
	if len(wrapped.Error) > 0 {
		// error as a ZodError object: {"name":"ZodError","message":"<issues JSON>"}
		var zerr struct {
			Name    string `json:"name"`
			Message string `json:"message"`
		}
		if json.Unmarshal(wrapped.Error, &zerr) == nil && zerr.Name == "ZodError" {
			if d := firstZodIssue([]byte(zerr.Message)); d != "" {
				return snippet([]byte(d)), d
			}
		}
		// error as a bare array of zod issues.
		if d := firstZodIssue(wrapped.Error); d != "" {
			return snippet([]byte(d)), d
		}
		// error as a FLATTENED zod error: {"formErrors":[...],"fieldErrors":{"<field>":["<msg>"]}}
		// (the shape zod's .flatten() emits — what the apps store endpoint returns
		// for a bad --kind/--sort/--category enum). Surface the field-specific
		// message so it names the bad field + constraint, staying in sync with the
		// backend enum (no client-side allowlist to drift).
		if d := flattenedZodDetail(wrapped.Error); d != "" {
			return snippet([]byte(d)), d
		}
		// error as a plain string.
		var s string
		if json.Unmarshal(wrapped.Error, &s) == nil && s != "" {
			return snippet([]byte(s)), s
		}
	}
	if wrapped.Message != "" {
		return snippet([]byte(wrapped.Message)), wrapped.Message
	}
	return "", ""
}

// firstZodIssue parses a JSON array of zod issues and renders the first one that
// carries a message as `field — message` (or just the message when the issue
// has no path). Returns "" when arr is not a parseable non-empty issue array.
func firstZodIssue(arr []byte) string {
	var issues []struct {
		Path    []json.RawMessage `json:"path"`
		Message string            `json:"message"`
	}
	if json.Unmarshal(arr, &issues) != nil {
		return ""
	}
	for _, is := range issues {
		if strings.TrimSpace(is.Message) == "" {
			continue
		}
		if field := zodPath(is.Path); field != "" {
			return field + " — " + is.Message
		}
		return is.Message
	}
	return ""
}

// flattenedZodDetail renders a concise detail from a FLATTENED zod error body —
// the shape `zod`'s `.flatten()` produces and the apps-store endpoint returns:
//
//	{"formErrors":["..."],"fieldErrors":{"sort":["Invalid enum value..."]}}
//
// It prefers the first field-specific message, rendered as `field — message`
// (matching firstZodIssue's format), so the user sees WHICH flag was wrong and
// WHY; it falls back to the first top-level formError. Returns "" when err is
// not this shape or carries no message. fieldErrors is decoded into an ordered
// slice (not a map) so the reported field is DETERMINISTIC — Go map iteration
// order is random, and a stable message keeps the field-mapping tests meaningful.
func flattenedZodDetail(errBody []byte) string {
	var flat struct {
		FormErrors  []string        `json:"formErrors"`
		FieldErrors json.RawMessage `json:"fieldErrors"`
	}
	if json.Unmarshal(errBody, &flat) != nil {
		return ""
	}
	// fieldErrors as an ordered list of {field, [messages]} pairs.
	dec := json.NewDecoder(strings.NewReader(string(flat.FieldErrors)))
	if _, err := dec.Token(); err == nil { // consume the opening '{'
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				break
			}
			field, _ := keyTok.(string)
			var msgs []string
			if err := dec.Decode(&msgs); err != nil {
				break
			}
			for _, m := range msgs {
				if strings.TrimSpace(m) != "" {
					if field != "" {
						return field + " — " + m
					}
					return m
				}
			}
		}
	}
	for _, m := range flat.FormErrors {
		if strings.TrimSpace(m) != "" {
			return m
		}
	}
	return ""
}

// zodPath renders a zod issue's path (a list of string keys and/or numeric
// indices) as a dotted field name, e.g. ["sort"] -> "sort", ["items",0,"id"] ->
// "items.0.id". Each element is a JSON string or number; strings are unquoted.
func zodPath(path []json.RawMessage) string {
	parts := make([]string, 0, len(path))
	for _, p := range path {
		var s string
		if json.Unmarshal(p, &s) == nil {
			parts = append(parts, s)
			continue
		}
		parts = append(parts, strings.TrimSpace(string(p)))
	}
	return strings.Join(parts, ".")
}

// maxResponseBody bounds how many bytes of a single HTTP response body the
// client reads into memory. It is deliberately far above any real Civitai JSON
// page — a `models search --limit 100` page tops out at a few MB — so a genuine
// API response is NEVER truncated, while a pathological/runaway body still can't
// exhaust memory. The previous 1 MiB cap silently truncated any response over
// ~1 MiB mid-JSON (e.g. `models search --limit 20`, ~1.04 MiB), so json.Unmarshal
// failed with a misleading "unexpected response (status 200)".
const maxResponseBody = 64 << 20 // 64 MiB

// maxBody returns the effective per-response body cap: the Client override when
// set (tests use a small value), else maxResponseBody.
func (c *Client) maxBody() int64 {
	if c.MaxResponseBody > 0 {
		return c.MaxResponseBody
	}
	return maxResponseBody
}

// readBody reads an entire HTTP response body, bounded by the client's cap.
func (c *Client) readBody(body io.Reader) ([]byte, error) {
	return readResponseBody(body, c.maxBody())
}

// readResponseBody reads an entire HTTP response body, bounded by limit. It
// reads one byte past the cap so it can DETECT an over-limit body and return a
// clear error instead of silently handing truncated bytes to json.Unmarshal —
// a silent truncation is exactly what caused the 1 MiB-cap bug. Under the cap it
// returns the full body (never truncating a real response).
func readResponseBody(body io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return raw, err
	}
	if int64(len(raw)) > limit {
		return raw[:limit], fmt.Errorf("response body exceeded %d MiB limit", limit>>20)
	}
	return raw, nil
}

// snippet renders SERVER-SUPPLIED bytes into the human-readable tail of an
// error message: it removes the runes that must not reach a terminal, then
// bounds the length so a huge response can't flood it.
//
// 🔴 EVERY ARGUMENT THIS FUNCTION IS EVER GIVEN IS THE SERVER'S OWN BYTES — the
// 2xx body that failed to decode, the API's `{"error":…}`/`{"message":…}` text,
// a zod issue out of a 400, a retry-exhaustion body, a FlexString value. None of
// it is anything the user typed, which is what makes an unconditional strip
// correct here and would make it wrong one layer up (internal/saferune's package
// doc states that rule and what it costs; do not restate the class here).
//
// 🔴 IT STRIPS BECAUSE THE OUTPUT REACHES A RAW TERMINAL WITH NO OTHER GATE.
// cmd/civitai/main.go prints `Error: <err>` straight to stderr — internal/cmd's
// safeTerm sits on the HUMAN RENDERERS, not on the error path — so before this,
// a 200 body containing `\x1b[1A\x1b[2K` could overwrite the CLI's own preceding
// output from inside an error message. Truncating first would not have helped:
// the escape needs a dozen bytes and the budget is 500.
//
// The strip runs BEFORE the bound so the 500 bytes are 500 bytes the user can
// actually see, rather than a budget an invisible run can eat.
//
// 🔴 THE LAYERING COST, STATED RATHER THAN HIDDEN: this makes pkg/civitai — the
// public SDK — depend on internal/saferune, and it means an SDK consumer that is
// not a terminal sees an error string with those runes already removed. That was
// chosen over the two alternatives. Filtering at the print site in
// cmd/civitai/main.go would apply the class to EVERY error, including the ones
// that echo what the user typed, which is exactly the regression civitai/cli#393
// exists to prevent. Re-deriving the class inside pkg/civitai would be a second
// table, which is the OTHER half of #393. The unaffected byte path is Raw: it is
// returned to the caller unstripped, so nothing machine-readable passes through
// here.
func snippet(raw []byte) string {
	s := strings.TrimSpace(saferune.Strip(string(raw)))
	const max = 500
	if len(s) > max {
		// Back up to a rune start: a byte-index cut can land inside a multi-byte
		// rune and return invalid UTF-8 (civitai/cli#627). For valid UTF-8 this
		// keeps 497–500 bytes. The bound stops a body of invalid continuation
		// bytes from backing the cut to nothing; such a body was invalid UTF-8
		// before it reached here and stays so.
		cut := max
		for cut > max-utf8.UTFMax && !utf8.RuneStart(s[cut]) {
			cut--
		}
		return s[:cut] + "…"
	}
	return s
}
