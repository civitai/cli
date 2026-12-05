package civitai

import (
	"context"
	"net/url"
	"strings"
)

// AppCatalogPath is the app catalog's route under BaseURL.
const AppCatalogPath = "/api/v1/apps"

// AppCatalogURN is the app catalog as the public registry advertises it. Its
// endpoint is the list route itself (GET {endpoint} lists, GET
// {endpoint}/{slug} is one app), so it composes exactly as BaseURL +
// AppCatalogPath does: https://civitai.com/api/v1/apps in production.
const AppCatalogURN = "urn:apps.civitai.com:service/app-catalog@1"

// getCatalogInto is getInto for the app catalog: sub ("" or "/{slug}") is
// appended to the catalog endpoint, which Services resolves when set and is
// BaseURL + AppCatalogPath otherwise. A resolved endpoint that gives no HTTP
// answer or a 5xx (after getWithRetry's own retries) is failed over: the
// resolver drops it and the request is retried ONCE at BaseURL +
// AppCatalogPath. A 4xx is the catalog's real answer and is returned as is.
// Status classification, the retry/backoff and the 2xx decode are getInto's
// own (getRawAt, readError, decodeBody), so the two cannot answer differently.
func (c *Client) getCatalogInto(ctx context.Context, sub string, q url.Values, out any) ([]byte, error) {
	fixed := c.BaseURL + AppCatalogPath
	endpoint := fixed
	if c.Services != nil {
		// A credential attached to the request (or one that could not be read,
		// which the request itself will then fail on) pins the endpoint to
		// BaseURL's host; an anonymous read takes any allowed host.
		resolve := c.Services.Resolve
		if tok, terr := c.token(ctx); terr != nil || tok != "" {
			resolve = func(ctx context.Context, urn string) (string, string, error) {
				return c.Services.ResolveCredentialed(ctx, urn, c.BaseURL)
			}
		}
		if ep, _, err := resolve(ctx, AppCatalogURN); err == nil && ep != "" {
			endpoint = strings.TrimRight(ep, "/")
		}
	}
	path := AppCatalogPath + sub
	status, raw, err := c.getRawAt(ctx, endpoint+sub, path, q)
	if endpoint != fixed && endpointDown(status, err) {
		c.Services.FailOver(AppCatalogURN)
		status, raw, err = c.getRawAt(ctx, fixed+sub, path, q)
	}
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, readError(status, raw)
	}
	return decodeBody(path, status, raw, out)
}

// token is the credential a request would carry: "" when there is no token
// source or it yields none (an anonymous read).
func (c *Client) token(ctx context.Context) (string, error) {
	if c.Tokens == nil {
		return "", nil
	}
	return c.Tokens.Token(ctx)
}

// endpointDown reports whether a request's outcome says the endpoint itself is
// failing — a 5xx (getWithRetry reports an exhausted 502/503/504 as that
// status WITH an error) or a transport error (no HTTP answer) — as opposed to
// the service answering. A token or filesystem error is neither.
func endpointDown(status int, err error) bool {
	if status >= 500 {
		return true
	}
	return err != nil && IsTransportError(err)
}

// The App Store discovery read surface — GET /api/v1/apps (list) and
// GET /api/v1/apps/{slug} (detail). These back `civitai app list` / `app view`.
//
// The endpoint serves the unified `/apps` marketplace over BOTH kinds of app
// (`onsite` AppBlocks and `offsite` external/connect listings) from the durable
// AppListing record. It is filter-based discovery only — kind/category/sort +
// keyset cursor paging — with NO free-text query or slot filter (the store
// service exposes neither; keyword search is a deferred follow-up). The bearer
// is optional server-side but the CLI requires login for a stable caller
// identity (per-user rate-limit + the auto-widening visibility scope).
//
// The Go structs below MIRROR the backend public DTOs field-for-field (json
// tags track `ListingCard` / `ListingDetail` in
// civitai:src/server/schema/blocks/app-listing-read.schema.ts EXACTLY, like
// HashMatch tracks the by-hash endpoint) — the DTOs are a public-field
// allowlist, so a backend field rename would silently null a column here and
// the field-mapping tests are the guard.

// ListingCreatorChip is the public creator chip (id/username/image only — no
// PII). It is `null` in JSON only when the owner row vanished, so the field is a
// pointer on the card/detail structs.
type ListingCreatorChip struct {
	ID int `json:"id"`
	// Username is a FlexString, not a string: an all-digit username arrives as a
	// bare JSON number. See FlexString — do not "fix" it back to a string.
	Username FlexString `json:"username"`
	Image    string     `json:"image"`
}

// ListingRecommend is the recommend rollup read from the AppListingMetric
// rollup. RecommendPct is a POINTER because it is `null` (not 0) when there are
// no reviews yet — so the CLI can render "no reviews" instead of a bogus "0%".
type ListingRecommend struct {
	RecommendedCount    int `json:"recommendedCount"`
	NotRecommendedCount int `json:"notRecommendedCount"`
	// RecommendPct is up/(up+down) in [0,1], or nil when there are no reviews.
	RecommendPct *float64 `json:"recommendPct"`
}

// AppCardKindData is the discriminated kind-specific card data. The backend
// emits ONLY the fields for the row's `kind` (onsite: appBlockId/hasPage;
// offsite: subKind/externalUrl); a flat struct captures both shapes with the
// absent side left zero — Kind is the discriminator to read.
type AppCardKindData struct {
	Kind string `json:"kind"`
	// onsite:
	AppBlockID string `json:"appBlockId"`
	HasPage    bool   `json:"hasPage"`
	// offsite:
	SubKind     string `json:"subKind"`
	ExternalURL string `json:"externalUrl"`
}

// AppCard is one store card over EITHER kind (the unified `/apps` grid item).
// Mirrors backend `ListingCard`. Nullable string fields (tagline/category/…)
// are plain strings — a JSON null decodes to "" and renders as a dash.
type AppCard struct {
	ID            string              `json:"id"`
	Slug          string              `json:"slug"`
	Kind          string              `json:"kind"`
	Name          string              `json:"name"`
	Tagline       string              `json:"tagline"`
	Category      string              `json:"category"`
	ContentRating string              `json:"contentRating"`
	IconURL       string              `json:"iconUrl"`
	CoverURL      string              `json:"coverUrl"`
	Creator       *ListingCreatorChip `json:"creator"`
	Recommend     ListingRecommend    `json:"recommend"`
	ReviewCount   int                 `json:"reviewCount"`
	KindData      AppCardKindData     `json:"kindData"`
}

// AppSearchResult bundles the parsed cards + pagination metadata with the body
// that decoded, for --json passthrough. Raw is NOT promised to be the server's
// own bytes: see EscapeJSONStringControlChars for the one case where it is the
// repaired body instead. It uses the shared Metadata type —
// exactly like every other Search* result — so CursorString + printPageFooter
// work unchanged; the apps endpoint populates only nextCursor/nextPage on it
// (keyset cursor pagination, no page/offset).
type AppSearchResult struct {
	Items    []AppCard `json:"items"`
	Metadata Metadata  `json:"metadata"`
	Raw      []byte    `json:"-"`
}

// SearchApps calls GET /api/v1/apps with the given query params (kind, category,
// sort, cursor, limit — encoded from q). It returns a SINGLE page plus the next
// cursor in Metadata; the caller paginates by feeding Metadata.CursorString()
// back as `cursor` (it does NOT auto-page), mirroring SearchModels/SearchImages.
//
// This is filter-based discovery: the endpoint accepts no free-text `query` or
// `slot` param (the store service supports neither). Free-text search is a
// separate service (the apps platform's app-search), which `civitai app search`
// calls directly; it is not part of this SDK.
func (c *Client) SearchApps(ctx context.Context, q url.Values) (*AppSearchResult, error) {
	var res AppSearchResult
	raw, err := c.getCatalogInto(ctx, "", q, &res)
	if err != nil {
		return nil, err
	}
	res.Raw = raw
	return &res, nil
}

// ListingScreenshot is one ordered gallery screenshot on the detail page.
type ListingScreenshot struct {
	URL     string `json:"url"`
	Caption string `json:"caption"`
}

// AppDetailKindData is the discriminated kind-specific action data on the detail
// page. Mirrors backend `ListingDetailKindData` — onsite adds `liveUrl` (the
// already-public standalone block origin), offsite adds `connectClientId` (the
// public OAuth client_id, NOT a secret). Kind is the discriminator.
type AppDetailKindData struct {
	Kind string `json:"kind"`
	// onsite:
	AppBlockID string `json:"appBlockId"`
	HasPage    bool   `json:"hasPage"`
	LiveURL    string `json:"liveUrl"`
	// offsite:
	SubKind         string `json:"subKind"`
	ExternalURL     string `json:"externalUrl"`
	ConnectClientID string `json:"connectClientId"`
}

// AppDetail is the full public detail for one approved listing (card fields +
// gallery + body). Mirrors backend `ListingDetail`. SerialID is the integer
// surrogate key carried for the comments discussion; the store `id` is a TEXT
// ULID.
type AppDetail struct {
	ID            string              `json:"id"`
	SerialID      int                 `json:"serialId"`
	Slug          string              `json:"slug"`
	Kind          string              `json:"kind"`
	Name          string              `json:"name"`
	Tagline       string              `json:"tagline"`
	Description   string              `json:"description"`
	Category      string              `json:"category"`
	ContentRating string              `json:"contentRating"`
	IconURL       string              `json:"iconUrl"`
	CoverURL      string              `json:"coverUrl"`
	Creator       *ListingCreatorChip `json:"creator"`
	Recommend     ListingRecommend    `json:"recommend"`
	ReviewCount   int                 `json:"reviewCount"`
	Screenshots   []ListingScreenshot `json:"screenshots"`
	KindData      AppDetailKindData   `json:"kindData"`
}

// GetApp calls GET /api/v1/apps/{slug}. Returns the parsed detail and the raw
// body (for --json), like GetModel/GetArticle. A missing / out-of-scope slug
// yields HTTP 404, which readError classifies as ErrNotFound (the entrypoint
// maps it to the not-found exit code) — the detail endpoint 404s natively, so
// no empty-search faking is needed.
func (c *Client) GetApp(ctx context.Context, slug string) (*AppDetail, []byte, error) {
	var d AppDetail
	raw, err := c.getCatalogInto(ctx, "/"+url.PathEscape(slug), nil, &d)
	if err != nil {
		return nil, nil, err
	}
	return &d, raw, nil
}
