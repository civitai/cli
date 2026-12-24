package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/civitai/cli/internal/genapi"
	"github.com/civitai/cli/internal/ui"
	"github.com/civitai/cli/pkg/civitai"
)

// blobFetcher issues a GET for one presigned output URL and returns the open
// response for streaming; the caller closes the body.
//
// 🔴 It is wired to civitai.Client.DownloadPresigned, NOT DownloadFile. Blob
// URLs are presigned — they carry their own authorization and need no bearer
// token — and they are served from a *.civitai.com host, which
// isTrustedDownloadHost treats as trusted. So DownloadFile would attach the
// user's FULL-SCOPE personal API key to a request that does not need it. See
// the PresignedDownloader doc in pkg/civitai for why this is a separate seam
// rather than a weakened predicate.
type blobFetcher func(ctx context.Context, fileURL string) (*http.Response, error)

// safeExtension bounds an extension taken from a SERVER-supplied URL: a leading
// dot and 1-8 alphanumerics. Anything else is replaced with .bin rather than
// pasted into a filename.
var safeExtension = regexp.MustCompile(`^\.[A-Za-z0-9]{1,8}$`)

// blobExtension derives an output file's extension from its URL path.
//
// It is deliberately derived from the URL and not from the response's
// Content-Type: the target path has to be known BEFORE the request, so that a
// collision with an existing file is refused without any bytes moving (and
// without burning a presigned URL that is already counting down to expiry).
func blobExtension(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ".bin"
	}
	return boundedExtension(path.Ext(u.Path))
}

// boundedExtension is the ONE bound on what {ext} may expand to: a dot plus 1-8
// alphanumerics, lower-cased, else ".bin". Every extension source passes
// through it, so no caller can hand renderOutName raw server text.
func boundedExtension(ext string) string {
	if !safeExtension.MatchString(ext) {
		return ".bin"
	}
	return strings.ToLower(ext)
}

// defaultExtensionByBlobType is the extension an output is named with when
// neither its URL nor its blob id carries one. Each row is the site's own
// answer, and a type with none stays ".bin" rather than being guessed:
//
//   - video: the generator's download table, verbatim (civitai/civitai ->
//     src/components/ImageGeneration/utils/output-download.ts:8
//     `DEFAULT_EXTENSION = { video: 'mp4' }`).
//   - audio: that table has no audio row, so this is the site's media-URL
//     table instead (src/client-utils/edge-url.ts:42-46 `typeExtensions`,
//     `audio: '.mp3'`), and it agrees with what ACE emits when no cover is
//     sent — "the song stays an MP3" (src/server/services/orchestrator/
//     form-graph/ace.handler.ts:95-97); this CLI never sends a cover. NOT
//     observed on a live run from this CLI: none was submitted, because a
//     submit spends Buzz.
var defaultExtensionByBlobType = map[string]string{"video": ".mp4", "audio": ".mp3"}

// outputExtension decides an output's {ext}, from the most to the least
// specific evidence:
//
//  1. the URL path's extension — what every image output has always used, so
//     an image run names its files exactly as before;
//  2. the blob ID's extension — what the SITE names a download by (output-
//     download.ts reads `output.id`; the platform's own fixtures use ids like
//     `c.mp4`). NOT observed on a live video run from this CLI — none was
//     submitted, because a submit spends Buzz;
//  3. the blob TYPE's default — the site's `video -> mp4`.
//
// 🔴 Without 2 and 3 a video whose URL path carried no extension would be saved
// as `<n>.bin` — a playable clip under a name no player opens. (1) stays first,
// so an output whose URL already carried an extension is named exactly as
// before; only an output that used to fall through to `.bin` can change name.
func outputExtension(o genapi.Output) string {
	if o.URL != nil {
		if ext := blobExtension(*o.URL); ext != ".bin" {
			return ext
		}
	}
	if ext := boundedExtension(path.Ext(o.ID)); ext != ".bin" {
		return ext
	}
	if ext, ok := defaultExtensionByBlobType[strings.ToLower(strings.TrimSpace(o.Type))]; ok {
		return ext
	}
	return ".bin"
}

// defaultOutNameTemplate is the historical scheme `<workflowId>-<n>.<ext>`,
// written as a template on purpose: --out-name added a SECOND way to name an
// output, and a separate hard-coded default path would be a second naming rule
// to keep in step with the containment guard below. There is one renderer.
const defaultOutNameTemplate = "{workflow}-{n}{ext}"

// outNamePlaceholder matches ANY {...} span, including ones this CLI does not
// know. Matching only the three supported names would let `{workflowid}` fall
// through as literal text and land in a filename, which is how a typo becomes a
// mystery file instead of an error.
var outNamePlaceholder = regexp.MustCompile(`\{[^{}]*\}`)

// renderOutName expands an --out-name template for output n. An empty template
// means the default scheme.
//
// 🔴 BOTH INPUTS ARE UNTRUSTED. The workflow id is SERVER-supplied and the
// template is USER-supplied, and the rendered value is the only thing that
// decides where bytes land — a value like "../../.bashrc" must never be able to
// write outside the chosen directory. This function bounds what each
// placeholder can expand to (the id to a bare basename, {ext} to blobExtension's
// bounded value, {n} to a decimal integer); outputTarget is what enforces
// containment on the whole rendered name, and planOutputTarget is what keeps the
// two from ever being called apart.
func renderOutName(tmpl, workflowID string, n int, ext string) (string, error) {
	// Only a TRULY empty template means "use the default" — the flag's own zero
	// value. A whitespace-only template is a mistake the user typed, and both
	// available silent answers are wrong: writing a file named "   ", or quietly
	// substituting the default scheme they were trying to replace. It falls
	// through to the empty-render refusal below.
	if tmpl == "" {
		tmpl = defaultOutNameTemplate
	}
	base := filepath.Base(strings.TrimSpace(workflowID))
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) || base == "/" {
		return "", fmt.Errorf("the server returned an unusable workflow id %q — cannot build an output filename", workflowID)
	}

	var unknown string
	rendered := outNamePlaceholder.ReplaceAllStringFunc(tmpl, func(ph string) string {
		switch ph {
		case "{workflow}":
			return base
		case "{n}":
			return strconv.Itoa(n)
		case "{ext}":
			// The BOUNDED extension, never raw server text: boundedExtension
			// replaces anything that is not a dot plus 1-8 alphanumerics with
			// .bin, whichever source (outputExtension) the caller took it from.
			return boundedExtension(ext)
		}
		if unknown == "" {
			unknown = ph
		}
		return ph
	})
	if unknown != "" {
		return "", fmt.Errorf(
			"unknown placeholder %s in --out-name %q — the supported placeholders are {workflow}, {n} and {ext}; {ext} carries its own leading dot, so the default is %q",
			unknown, tmpl, defaultOutNameTemplate)
	}
	if strings.TrimSpace(rendered) == "" {
		return "", fmt.Errorf(
			"--out-name %q renders an empty file name — the template must produce a name, e.g. 'img-{n}{ext}'", tmpl)
	}
	return rendered, nil
}

// outputTarget resolves one rendered file name against outDir.
//
// 🔴 THE CONTAINMENT GUARD, and it REFUSES rather than sanitising. Silently
// stripping a traversal writes a file the user did not ask for, under a name
// they did not choose, with nothing on screen saying so — the traversal becomes
// invisible instead of impossible.
//
// It is deliberately STRUCTURAL rather than spelled: the last check does not
// hunt for separators in the text, it resolves the join and refuses unless the
// result sits DIRECTLY inside outDir. A spelling check has to enumerate every
// way a separator can be written; comparing the resolved parent cannot be
// spelled around. The two literal checks in front of it exist because
// filepath.Join CLEANS its result, so "." and ".." resolve to real directories
// that can satisfy a parent comparison (outDir "/" plus name "." is the case
// that gets through). One guard, one error — they are alternative ways for the
// same rule to be violated, not three separate rules.
func outputTarget(outDir, name string) (string, error) {
	target := filepath.Join(outDir, name)
	if name == "." || name == ".." || name != filepath.Base(name) || filepath.Dir(target) != filepath.Clean(outDir) {
		return "", fmt.Errorf(
			"the output file name %q would not land directly in the output directory %q — it resolves to %q. An output name must be a plain file name: a path separator or \"..\" is refused, not stripped. Fix the --out-name template, and use --out-dir to choose the directory",
			name, outDir, target)
	}
	return target, nil
}

// planOutputTarget is the ONE place an output's path is decided.
//
// Both callers go through it: validateGenerateOpts renders a PROBE before
// anything is submitted, so a broken template is a usage error instead of a
// post-charge dead end, and downloadOutputs renders the real ones. A second path
// would be a second rule, and the rule here is a security boundary.
func planOutputTarget(tmpl, outDir, workflowID string, n int, ext string) (string, error) {
	name, err := renderOutName(tmpl, workflowID, n, ext)
	if err != nil {
		return "", err
	}
	return outputTarget(outDir, name)
}

// reportExcludedOutputs prints, per excluded output, WHY it is not being saved.
//
// 🔴 This is not decoration. A `succeeded` workflow can carry outputs that are
// moderation-blocked, never landed, or user-hidden, and the CLI must not filter
// them out silently: the visible symptom of doing so is "the command said it
// worked and I got two files instead of the four I paid for", with nothing on
// screen explaining the gap.
//
// `settled` reports that the caller has ALREADY printed this workflow's own
// transaction record immediately above (see reportWorkflowSettlement). It comes
// in as the return value of that print rather than being re-derived here, so the
// "printed above" pointer cannot claim a block that was never rendered.
//
// 🔴 THE REPETITION RULE, AND THE ATTRIBUTION IT MUST NOT COST
// (civitai/cli#367, review rounds 2 and 3). The server records its failure
// reason on the STEP, so every output of a failed step carries the identical
// string; a `--quantity 10` run that produced nothing printed it once per
// excluded output plus once in the caller's own error — eleven copies of one
// sentence, burying anything that differed.
//
// 🔴 ROUND 2 FIXED THAT BY OVER-SUPPRESSING, AND THE FIX WAS WORSE THAN THE BUG.
// `reportedElsewhere` was fed the WHOLE workflow's reason set, and every output's
// step reasons are by construction a subset of it — so the fallback fired for
// every output on every multi-step failure and the list read
//
//   - out_1: not available (the job finished without producing a usable file)
//   - out_2: not available (the job finished without producing a usable file)
//
// on a workflow whose two steps died of two DIFFERENT causes. Which paid output
// died of what is the one thing this list knows and the workflow-level block
// does not; trading it for one line is not a de-duplication.
//
// So the rule is keyed on whether attribution carries INFORMATION, not on
// whether a string has been seen:
//
//   - Several DISTINCT reasons among the excluded outputs -> every output states
//     its own, always. A reason shared by two differing outputs is therefore
//     printed twice; that is deliberate, because the alternative is a list that
//     cannot be read per-row.
//   - Exactly ONE distinct reason -> attribution is vacuous (they all died of
//     the same thing), so it is printed once: on the first output, or not at all
//     when `reportedElsewhere` says the caller has already rendered it.
//
// `reportedElsewhere` is therefore ONLY for a caller writing to THIS SAME
// STREAM. printWorkflow passes nil deliberately: its block goes to stdout and
// this list to stderr, so `civitai workflows get X >file` would otherwise leave
// the terminal holding nothing but the generic sentence.
//
// The fallback wording is not spelled here: the output is copied with its step
// reasons cleared and handed back to genapi.ExclusionReason, so the two
// renderings cannot drift into two different sentences.
func reportExcludedOutputs(errw io.Writer, excluded []genapi.Output, settled bool, reportedElsewhere []string) {
	if len(excluded) == 0 {
		return
	}
	st := ui.For(errw)
	fmt.Fprintln(errw, st.Warn(fmt.Sprintf(
		"%d output(s) will NOT be saved — they are not deliverable results:", len(excluded))))

	// Does naming a reason per output tell the reader anything they could not
	// get from one line? Only if the outputs disagree about it.
	attributionDiscriminates := distinctReasonSets(excluded) > 1

	seen := make(map[string]bool, len(reportedElsewhere))
	for _, r := range reportedElsewhere {
		seen[r] = true
	}
	for _, o := range excluded {
		if !attributionDiscriminates && allSeen(o.StepErrors, seen) {
			o.StepErrors = nil
		} else {
			for _, r := range o.StepErrors {
				seen[r] = true
			}
		}
		// The reason is SERVER free text and safeTerm keeps newlines, so a
		// multi-line one is indented to stay visibly inside this list item —
		// see indentContinuation. The id is server-origin too.
		fmt.Fprintf(errw, "    - %s: %s\n", safeTermSingle(dashIfEmpty(o.ID)),
			indentContinuation(safeTerm(genapi.ExclusionReason(o)), "      "))
	}
	// 🔴 The second half of this line used to read "a blocked or missing output
	// is not refunded". That is true of a HARD block and false of the commonest
	// soft one: a mature-content output is `canUpgrade`, where the server's own
	// wording is "your Buzz is held, not lost" and the non-yellow debits are
	// credited back when the user unlocks it
	// (`civitai/civitai → src/server/services/orchestrator/poll-iteration.ts`,
	// `src/components/ImageGeneration/QueueItem.tsx`). The workflow HAS been
	// charged — that half is not in doubt, and stays — but the CLI cannot see
	// the Buzz ledger and cannot tell the two exclusion kinds apart from the
	// payload, so it must not settle the refund question in either direction.
	// See AGENTS.md item 28 and #278.
	//
	// 🔴 #346 SPLIT THIS SENTENCE IN TWO, AND THE SPLIT IS A SUBTRACTION. When the
	// caller has just printed the workflow's own debits and credits, telling the
	// user that this CLI cannot see the ledger and pointing them at
	// /user/transactions is false in context — the workflow-level record is on
	// screen. The replacement still answers nothing: it states what this CLI does
	// not do (map a charge onto individual outputs — a claim about this program,
	// which is checkable) and points at the entries. It does NOT say the server
	// has no per-output record; that would be a claim about a payload this build
	// has only seen one shape of. Where no settlement was printed, the original
	// sentence is unchanged.
	fate := "Whether any of that charge comes back depends on why each output was excluded and is decided server-side; " +
		buzzLedgerUnknownNote + "."
	if settled {
		fate = "This CLI does not map a charge onto individual outputs; " + workflowSettlementPrintedNote + "."
	}
	fmt.Fprintln(errw, st.Dim("These were part of the workflow you were charged for. "+fate))
}

// distinctReasonSets counts how many DIFFERENT step-reason sets the excluded
// outputs carry. Outputs with no reason at all are not counted: a
// moderation-blocked output alongside one that never landed does not make the
// server's account ambiguous, because only one of them has an account.
//
// The set, not the individual reason, is the unit — two outputs disagree when
// their lists differ, even if they share an entry.
//
// ORDER is significant, and that is a live property: joinReasons emits the slice
// in order, so ["A","B"] and ["B","A"] produce two different sentences and the
// outputs carrying them have not said the same thing.
//
// REPETITION is significant too, but it is currently UNREACHABLE, and calling it
// "asserted in both directions" was an overstatement in this PR's description.
// `Output.StepErrors` has exactly one producer — `Step.failureReasons`, which
// this change made dedupe — so no payload can put a repeated entry in a reason
// set. Treating repetition as significant here is therefore DEFENSIVE against a
// second producer appearing, not a behaviour any input exercises today. If one
// ever does, this key already does the right thing.
//
// 🔴 THE KEY MUST BE INJECTIVE, AND A JOIN ON A SEPARATOR IS NOT.
// An earlier version joined on "\x00" under a comment asserting that a NUL
// "cannot appear in the key material … these strings reach us from JSON". That
// was FALSE and the comment was the bug: a JSON \u0000 escape is legal,
// encoding/json decodes it to a real NUL, Step.failureReasons only TrimSpaces
// (NUL is not whitespace), and safeTerm strips it at RENDER — long after this
// gate has already decided. Measured: a reason written "A\u0000B" survives decode
// intact at length 3, and ["A\x00B"] then keys identically to ["A","B"]. Two
// outputs that died of different, differently-rendering causes would collapse to
// the generic sentence: the regression this gate exists to prevent, reached
// through server-controlled text, in the silent direction.
//
// 🔴 Reachability, stated precisely: this proves the payload FORMAT permits a
// NUL. It is NOT an observation that the orchestrator ever emits one, and
// nothing here should be read as one. %q is used because correctness must not
// rest on a claim about the server's output that nobody has measured.
func distinctReasonSets(excluded []genapi.Output) int {
	seen := make(map[string]bool, len(excluded))
	for _, o := range excluded {
		if len(o.StepErrors) == 0 {
			continue
		}
		// %q quotes and escapes every element, so no element's content can be
		// confused with the delimiters between elements.
		seen[fmt.Sprintf("%q", o.StepErrors)] = true
	}
	return len(seen)
}

// allSeen reports whether EVERY reason in rs has already been rendered on this
// stream.
//
// 🔴 THIS COMMENT HAS NOW OVER-CLAIMED TWICE; THE THIRD VERSION STATES A
// PRECONDITION INSTEAD OF AN EQUIVALENCE. Draft one said a test pinned the
// ALL/ANY choice (no test did). Draft two said the two quantifiers "agree on
// every reachable input" — also false: with `seen` seeded by a STRICT SUBSET of
// the outputs' set (reportedElsewhere ["A"], every output ["A","B"]) ANY returns
// true where ALL returns false, and the reason then prints ZERO times.
//
// So the honest form is a precondition on the CALLER, not a property of this
// function:
//
//	`reportedElsewhere` must be a set the caller has ALREADY RENDERED IN FULL on
//	this same stream — never a partial or unrelated selection.
//
// Both call sites satisfy it by construction: waitAndCollect passes the whole
// `wf.FailureReasons()` (the exact set its error is about to print) or nil, and
// printWorkflow passes nil. Under that precondition, plus the
// `!attributionDiscriminates` gate — which means every excluded output carries
// an identical set — the set is wholly seen or wholly unseen and ALL and ANY
// agree, so a mutation to ANY is equivalent FOR THOSE CALLERS. It is not
// equivalent in general. A new caller passing a partial set makes this live, and
// ALL is the safe quantifier there: it re-states a sentence the reader may not
// have seen rather than suppressing one they have not.
//   - The empty-rs branch is documentation. With `rs` empty the caller's
//     else-branch is a no-op loop and `o.StepErrors = nil` a no-op assignment,
//     so both answers produce byte-identical output. It is written out because
//     "an output with no reason is not 'already reported'" is the sentence a
//     reader needs.
func allSeen(rs []string, seen map[string]bool) bool {
	if len(rs) == 0 {
		return false
	}
	for _, r := range rs {
		if !seen[r] {
			return false
		}
	}
	return true
}

// reportOutputCountMismatch warns when fewer deliverable outputs came back than
// were asked for. requested <= 0 means the user did not pass --quantity, so
// there is no number to compare against and nothing is claimed.
func reportOutputCountMismatch(errw io.Writer, requested, delivered int) {
	if requested <= 0 || delivered == requested {
		return
	}
	fmt.Fprintln(errw, ui.For(errw).Warn(fmt.Sprintf(
		"you asked for %d output(s) and %d are deliverable — the difference was charged for either way",
		requested, delivered)))
}

// blobStatusError maps a non-2xx blob fetch to an actionable error.
//
// It is separate from downloadStatusError (the model-file one) because the
// remedies are different: a blob URL is PRESIGNED and short-lived, so a 401/403
// here means the signature expired or was never valid — `civitai login` is not
// the answer, re-reading the workflow for a fresh URL is.
func blobStatusError(status int, name string) (err error) {
	defer func() { err = civitai.TagStatus(status, err) }()
	// 🔴 THE NAME IS SERVER-DERIVED AND main.go PRINTS err.Error() RAW —
	// civitai/cli#574. `name` is filepath.Base of a target built from
	// renderOutName, whose `{workflow}` comes off the wire. Gated ONCE here
	// rather than at each of the three returns below: they are three spellings
	// of one rule, and #566 exists because two spellings of one rule drifted
	// apart. This is the structural twin of download.go's downloadStatusError,
	// which #572 gated exactly this way — the two must not diverge.
	//
	// safeTermSingle, not safeTerm: every arm is one line, and saferune keeps
	// \n and \t by design, so safeTerm alone would let the server forge a line
	// (civitai/cli#577, the same lesson one command over).
	name = safeTermSingle(name)
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("the download link for %s was refused (HTTP %d) — output URLs are presigned and expire, so this usually means the link went stale; re-read the workflow with `civitai workflows get <workflow-id>` to get fresh links", name, status)
	case status == http.StatusNotFound:
		return fmt.Errorf("the download link for %s returned 404 — the output may have expired or been removed", name)
	default:
		return fmt.Errorf("download of %s failed (HTTP %d)", name, status)
	}
}

// downloadBlobTo streams one presigned URL to target.
//
// It deliberately reuses the existing machinery rather than reimplementing it:
// the transport (SSRF dial guard, https-per-redirect-hop, hop cap) comes from
// pkg/civitai via the fetcher, and the on-disk half — stale-.part self-heal,
// progress meter, cleanup-on-failure, atomic rename — is writePart, the same
// function `civitai download` uses. A fresh downloader would have discarded all
// of it.
func downloadBlobTo(ctx context.Context, fetch blobFetcher, out, errw io.Writer, fileURL, target string, force bool) error {
	name := filepath.Base(target)
	// An existing real DIRECTORY at target can never be installed: the rename
	// of the .part over it fails, so before civitai/cli#1030 the blob was
	// fetched IN FULL first and then thrown away. Refused before the fetch,
	// --force or not (--force replaces a file, never a directory). Same
	// predicate as `download`'s checkTargetNotDir (#1027), so a symlink to a
	// directory is still written: the rename replaces the link.
	//
	// downloadOutputs' pre-check refuses a directory at ANY target before the
	// first fetch (civitai/cli#1031); this is the FALLBACK for a directory that
	// appears after that check, and for a direct call. Removing the pre-check as
	// a "duplicate" of this one would let earlier outputs be fetched and saved
	// before the run fails partway. The error is untagged → exit 1, the
	// code the failed rename already exited with (an *os.LinkError is not a
	// network error, cmd/civitai's isNetworkErr).
	//
	// The advice names only generate's own output flags, both valid whenever
	// this runs (--no-download never reaches it). `target` is MIXED-origin and
	// gated for the reason the overwrite refusal below gives.
	if isRealDirectory(target) {
		return outputDirTargetError(target)
	}
	if !force {
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			return fmt.Errorf("refusing to overwrite the existing file %s — pass --force to replace it, or --out-dir <dir> to write somewhere else", safeTermSingle(target))
		}
	}
	if dir := filepath.Dir(target); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			// 🔴 `dir` IS DELIBERATELY UNGATED AND MUST STAY THAT WAY. It is
			// filepath.Dir(target) — the user's own `--out-dir`, never the
			// server's leaf, because outputTarget refuses any name that is not
			// its own filepath.Base. Sanitising it would strip USER-TYPED bytes,
			// which internal/saferune's rule forbids (civitai/cli#393).
			//
			// download.go carries the byte-identical line, also ungated, for the
			// same reason — #572 round 0 REMOVED a gate someone had added here.
			// A reader seeing one gated twin and one ungated one will try to
			// "fix" this. Do not. Pinned by TestCreateOutputDirectoryStaysUngated.
			return fmt.Errorf("create output directory %s: %w", dir, err)
		}
	}

	resp, err := fetch(ctx, fileURL)
	if err != nil {
		return fmt.Errorf("download %s: %w", safeTermSingle(name), safeTermErr(err))
	}
	defer resp.Body.Close()
	if err := blobStatusError(resp.StatusCode, name); err != nil {
		return err
	}

	partPath := target + ".part"
	written, _, err := writePart(resp.Body, partPath, errw, name, resp.ContentLength, false)
	if err != nil {
		return err
	}
	if err := os.Rename(partPath, target); err != nil {
		_ = os.Remove(partPath)
		return fmt.Errorf("install %s: %w", safeTermSingle(target), safeTermErr(err))
	}
	fmt.Fprintf(out, "Saved %s (%s)\n", safeTermSingle(target), humanBytes(written))
	return nil
}

// downloadOutputs writes every deliverable output into outDir under the
// outName template (empty = `<workflowId>-<n>.<ext>`) and returns the paths
// written.
//
// Target collisions are checked for EVERY file before the first byte moves, the
// same fail-safe ordering `civitai download` uses: a run that would overwrite an
// existing result must not first spend half the presigned URLs' remaining life
// downloading the ones that happened to come earlier.
//
// 🔴 There are THREE kinds of collision and all are checked in that same
// before-any-bytes window. One is a target that is an existing directory
// (civitai/cli#1030), which --force does NOT override — a rename cannot replace
// a directory. One is a target that already exists on disk as a file (--force
// overrides it). The other is a template that renders the SAME name for two
// outputs — an --out-name with no {n} — which --force does NOT override, because
// the run would silently overwrite its OWN outputs and the presigned URLs it
// spent getting them are not re-issuable. Discovered halfway through, that is
// unrecoverable; discovered here, it costs nothing.
func downloadOutputs(ctx context.Context, fetch blobFetcher, out, errw io.Writer, workflowID string, outputs []genapi.Output, outDir, outName string, force bool) ([]string, error) {
	type job struct {
		url    string
		target string
	}
	jobs := make([]job, 0, len(outputs))
	byTarget := make(map[string]int, len(outputs))
	for i, o := range outputs {
		if o.URL == nil || strings.TrimSpace(*o.URL) == "" {
			// 🔴 safeTermSingle, NOT safeTerm — THIS IS A SINGLE-LINE ERROR
			// SURFACE AND `o.ID` IS THE SERVER'S OWN BLOB ID. saferune keeps \n
			// and \t by design, so safeTerm alone lets the id forge a whole
			// line, and cmd/civitai/main.go prints `Error: <err>` to stderr with
			// no renderer in front of it. MEASURED on this line before the
			// change, with an id carrying `\x1b[1A\x1b[2K`, a newline and a tab:
			// esc=false (safeTerm did strip the escape), 1 forged newline, 1
			// surviving tab — i.e. half-closed exactly as civitai/cli#577
			// describes one command over.
			//
			// 🔴 IT IS REACHABLE WITHOUT ANY TOCTOU WINDOW, and round 1 of
			// civitai/cli#596 claimed it was already gated when what that commit
			// actually moved was reportExcludedOutputs' id one function away.
			// genapi.Deliverable is `Available && !blocked && !hidden` and says
			// nothing about a URL, so a payload with `"available": true` and
			// `"url": null` is partitioned into `kept` and arrives right here.
			return nil, fmt.Errorf("output %s is marked available but carries no URL — nothing to download", safeTermSingle(dashIfEmpty(o.ID)))
		}
		target, err := planOutputTarget(outName, outDir, workflowID, i+1, outputExtension(o))
		if err != nil {
			return nil, err
		}
		if first, dup := byTarget[target]; dup {
			return nil, fmt.Errorf(
				"outputs %d and %d would both be written to %q — this run produced %d outputs and the name is the same for each, so it would overwrite its own results. Include {n} in --out-name (e.g. 'img-{n}{ext}'); nothing was downloaded, and the outputs are still readable with `civitai workflows get %s`",
				first, i+1, target, len(outputs), safeTermSingle(workflowID))
		}
		byTarget[target] = i + 1
		jobs = append(jobs, job{url: *o.URL, target: target})
	}
	// A target that is an existing real directory is a collision too, and like
	// the duplicate-name one --force does not override it (a rename cannot
	// replace a directory). Checked here, over every job, so it is found before
	// the first byte moves rather than after earlier outputs were fetched
	// (civitai/cli#1031 round 0). downloadBlobTo keeps the same check as the
	// fallback for a directory that appears after this point.
	for _, j := range jobs {
		if isRealDirectory(j.target) {
			return nil, outputDirTargetError(j.target)
		}
	}
	if !force {
		var clashes []string
		for _, j := range jobs {
			if info, err := os.Stat(j.target); err == nil && !info.IsDir() {
				// 🔴 SANITISED HERE, NOT AT THE JOIN — civitai/cli#574 round 0.
				// This refusal was fully RAW: j.target is planOutputTarget's
				// output, whose {workflow} comes off the wire, so an uploader
				// could put `\x1b[1A\x1b[2K` — cursor-up plus erase-line, the
				// exact primitive safeTerm exists for — into the one error
				// standing between the user and an overwrite.
				//
				// 🔴 RE-MEASURED AT civitai/cli#596 ROUND 2: esc=true, ONE
				// forged newline, 1 tab. This comment and the test's header both
				// said "2 forged newlines" for two rounds. The message writes
				// two newlines of its OWN (header, then the trailer after the
				// row), so the ungated fixture renders THREE and only the third
				// is the server's. Method: revert this one expression to
				// `j.target` and run TestDownloadOutputsErrorsCannotForgeALine's
				// overwrite-refusal subtest — its counter reports "3 newline(s)
				// … want 2", on the `\x1b[1A\x1b[2K\nSaved …\tDONE` id this PR
				// ships. A count in a comment is a claim; this one was carried,
				// not re-derived.
				//
				// 🔴 AND THIS IS THE REACHABLE ONE. downloadBlobTo's own !force
				// refusal, which #574's table named, fires only in a TOCTOU
				// window because THIS check runs first over every job. #574's
				// six-row table was built by reading two functions and hardened
				// the branch users almost never hit while leaving this one raw.
				//
				// 🔴 `j.target` IS MIXED-ORIGIN AND GATING IT COSTS USER BYTES —
				// SAID HERE BECAUSE NO LEDGER CAN SAY IT. It is
				// planOutputTarget(outName, outDir, …): the server's
				// {workflow} expands into the leaf, and the directory is the
				// user's own --out-dir. So this is a documented saferune
				// exception, not an oversight — `download`'s mixed-origin target
				// path is one of the two saferune's package doc names (that set
				// is NOT closed; see it for the measured residue),
				// downloadBlobTo's own :420 refusal resolves it the same way, and
				// bareIdentArgs records the twin `downloadBlobTo::target` as
				// MIXED for the same trade.
				//
				// RESIDUAL, OPEN AND NOT CLOSED BY THIS: an --out-dir containing
				// a rune saferune strips (a U+2800, a variation selector) is
				// printed WITHOUT it, so the refusal names a directory that is
				// not the directory and a user who pastes it gets a path that
				// does not exist. That is the same papercut targetPath's comment
				// accepts on the download path, and it is accepted here for the
				// same reason: the leaf is mostly server bytes and this is the
				// one error standing in front of an overwrite.
				//
				// 🔴 THE LEDGER IS STRUCTURALLY BLIND TO THIS ARGUMENT, which is
				// why the decision is written in the code. bareIdentArgs
				// (safeterm_userinput_test.go) keys BARE IDENTIFIERS only;
				// `j.target` is a selector expression, so it never reaches
				// classifyBareIdents and no row was ever required. See the note
				// beside bareIdentArgs recording that blind spot.
				clashes = append(clashes, safeTermSingle(j.target))
			}
		}
		if len(clashes) > 0 {
			return nil, fmt.Errorf("refusing to overwrite %d existing file(s):\n  %s\nPass --force to replace them, or --out-dir <dir> to write somewhere else",
				len(clashes), strings.Join(clashes, "\n  "))
		}
	}

	written := make([]string, 0, len(jobs))
	for _, j := range jobs {
		if err := downloadBlobTo(ctx, fetch, out, errw, j.url, j.target, force); err != nil {
			return written, err
		}
		written = append(written, j.target)
	}
	return written, nil
}

// outputDirTargetError is the refusal of an output target that is an existing
// real directory (civitai/cli#1030), shared by downloadOutputs' before-any-bytes
// check and downloadBlobTo's fallback so the two cannot drift. The advice names
// only generate's own output flags. `target` is MIXED-origin (the server's
// {workflow} in the leaf) and is gated for the reason downloadOutputs' overwrite
// refusal gives.
func outputDirTargetError(target string) error {
	return fmt.Errorf("refusing to download to %s: it is an existing directory, which --force does not replace — move it aside, or write somewhere else with --out-dir <dir> or --out-name <template>", safeTermSingle(target))
}
