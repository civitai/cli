package genapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/civitai/cli/internal/redact"
	"github.com/civitai/cli/internal/saferune"
)

// GetWorkflowPath is the read-back query for one workflow.
//
// 🔴 It is deliberately `getWorkflow` and NOT `statusUpdate`, even though
// statusUpdate returns a smaller projection that looks better suited to a poll.
// Two reasons, both measured against the platform source
// (civitai/civitai -> src/server/routers/orchestrator.router.ts):
//
//   - `statusUpdate` is an `orchestratorGuardedProcedure` (:593) while
//     `getWorkflow` is a plain `orchestratorProcedure` (:203). The guard rejects a
//     MUTED user — so polling through statusUpdate would leave a restricted user
//     unable to read a workflow they had ALREADY PAID FOR. Reading is not
//     spending; it must not be gated behind the spend guard.
//   - `statusUpdate` is `getWorkflow(...)` plus a projection that DROPS the
//     workflow `metadata` (:2854-2861), which is where per-output user state
//     (the `hidden` flag) lives.
//
// Neither procedure is cached: the "3s server-side feed cache" that an earlier
// design revision cited is `QUERIED_WORKFLOWS_CACHE_TTL`, which belongs to
// `queryGeneratedImages`, not to this route. `getWorkflow` proxies straight
// through to the orchestrator. See PollConfig for what follows from that.
const GetWorkflowPath = "/api/trpc/orchestrator.getWorkflow"

// The orchestrator's workflow statuses, verbatim from the generated client's
// WorkflowStatus enum (@civitai/client -> types.gen.d.ts). There is no "pending"
// — a workflow that has not started yet is `unassigned`, `preparing` or
// `scheduled`.
const (
	StatusUnassigned = "unassigned"
	StatusPreparing  = "preparing"
	StatusScheduled  = "scheduled"
	StatusProcessing = "processing"
	StatusSucceeded  = "succeeded"
	StatusFailed     = "failed"
	StatusExpired    = "expired"
	StatusCanceled   = "canceled"
)

// terminalStatuses are the four statuses a workflow never leaves.
var terminalStatuses = map[string]bool{
	StatusSucceeded: true,
	StatusFailed:    true,
	StatusExpired:   true,
	StatusCanceled:  true,
}

// IsTerminalStatus reports whether s is a status a workflow never leaves.
//
// It fails toward KEEPING WAITING: an unrecognised status is reported
// non-terminal, so a status the platform adds after this build makes the poll
// run to its --timeout and print the re-attach command, rather than declaring a
// result the CLI cannot actually interpret. A wrong "done" is much worse than a
// slow "still waiting" — the first reports a fabricated outcome for a job the
// user paid for.
func IsTerminalStatus(s string) bool {
	return terminalStatuses[strings.ToLower(strings.TrimSpace(s))]
}

// Blob is one orchestrator output blob as it appears on the RAW workflow.
//
// 🔴 The field set here is the RAW `Blob`/`ImageBlob` from the orchestrator
// client, NOT the site's `NormalizedWorkflowStepOutput`. `orchestrator.getWorkflow`
// returns the orchestrator's own workflow untouched (router :203-207 hands the
// client result straight back), while the normalized shape is only produced by
// `formatGenerationResponse2` on OTHER routes. Two consequences that are easy to
// get wrong, and that a normalized-shape reader would silently get zero values
// for:
//
//   - `hidden` is NOT a blob field. It lives in the STEP's metadata, keyed by
//     blob id (`metadata.output[<id>].hidden`, legacy `metadata.images[<id>]`).
//     See stepMetadata.
//   - `seed` is NOT a blob field either. It is `metadata.params.seed` plus the
//     blob's index within the step.
type Blob struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	// Available reports that the blob has landed and its URL is fetchable.
	Available bool `json:"available"`
	// URL is presigned and EXPIRES (see URLExpiresAt). It needs no bearer token
	// — and must not be sent one; see the download seam in internal/cmd.
	URL          *string `json:"url"`
	URLExpiresAt *string `json:"urlExpiresAt"`
	NSFWLevel    *string `json:"nsfwLevel"`
	// BlockedReason is set only when moderation blocked the blob.
	BlockedReason *string `json:"blockedReason"`
	Width         *int    `json:"width"`
	Height        *int    `json:"height"`
}

// stepOutput covers the output containers an image-producing step can use, plus
// the video step's two (see Video below). The
// orchestrator's step output is a discriminated union keyed on the step's
// `$type`; rather than vendor the 51-engine table (this repo's anti-mirror
// rule), all three image-shaped containers are read and whichever is populated
// wins. `textToImage`/`imageGen` fill `images`, `comfy` fills `blobs`, and the
// upscaler/preprocess steps fill the single `blob`.
type stepOutput struct {
	Images []Blob `json:"images"`
	Blobs  []Blob `json:"blobs"`
	Blob   *Blob  `json:"blob"`
	// Video and AdditionalVideos are the `videoGen` step's containers — a
	// SINGULAR `video` (the primary slot) plus `additionalVideos` for engines
	// that batch several clips in one job. Read them exactly as the site does:
	// civitai/civitai -> src/server/services/orchestrator/
	// orchestration-new.service.ts `normalizeStepOutput`, case 'videoGen':
	// `[...(output.video ? [video] : []), ...(output.additionalVideos ?? [])]`;
	// the orchestrator client types them as `VideoGenOutput { video?: VideoBlob;
	// additionalVideos?: VideoBlob[] | null }`.
	//
	// 🔴 Without these two fields a succeeded videoGen workflow decodes to ZERO
	// outputs — none of images/blobs/blob is populated on a videoGen step — so
	// `generate` would report "succeeded but produced no deliverable outputs —
	// it was charged" for a clip sitting on the server, and `workflows get`
	// listed none (shown red against the pre-change decoder by
	// TestGetWorkflow_VideoGenStepYieldsItsClips). The video step's
	// `draftCache` blob is deliberately NOT read: it is an encrypted re-render
	// cache, not a deliverable.
	Video            *Blob  `json:"video"`
	AdditionalVideos []Blob `json:"additionalVideos"`
	// Errors is the orchestrator's own account of why the step failed, and it is
	// a SIBLING OF `images` INSIDE `output` — not a field on the step, and not an
	// array of objects. Measured across 8 real workflows (civitai/cli#367): the
	// key is always present; 5 of 6 `failed` workflows carried a populated array,
	// 1 carried an empty one, and the `canceled`/`succeeded` pair carried empty
	// ones. So a failed workflow with NO reason is a real, measured branch, not a
	// defensive one — see noFailureReasonNote in internal/cmd.
	//
	// 🔴 The strings are the SERVER's, and they are passed through verbatim. This
	// CLI does not classify them, map them to a table, enumerate the known ones
	// or match on their wording: that would be the vendored server table AGENTS.md
	// item 13 forbids on the generation path. All five populated samples were the
	// same reproduction, so they prove only that the field is populated and
	// readable — nothing about how the wording varies by cause.
	//
	// It is read independently of which blob container the step used, because it
	// is not part of the container union: an `imageGen` step fills `images` and a
	// `comfy` step fills `blobs`, and either can carry `errors` alongside.
	Errors []string `json:"errors"`
	// Message is the OTHER place the orchestrator writes a step's reason: a
	// `videoGen` step carries a single `output.message` instead of `errors`,
	// beside `externalTOSViolation: true` when the provider refused the content
	// (civitai/civitai -> src/server/services/blocks/workflow-failure.ts:8-12;
	// the site's own extractStepErrors reads it,
	// src/server/services/orchestrator/provider-errors.ts:46-49).
	//
	// 🔴 Before this field a refused video run printed "the orchestrator often
	// supplies no failure reason" while the payload said, verbatim, "The
	// request failed because the input image 'content[1]' may contain real
	// person" (measured, Seedance, workflow 8753561-20261204204114375-b6gd).
	// Passed through verbatim, like Errors.
	Message string `json:"message"`
	// ExternalTOSViolation is the provider's content refusal flag. It is a
	// structured boolean, not wording, so the CLI may branch on it: a refused
	// INPUT fails the same way on every re-run (see ContentRefused).
	ExternalTOSViolation bool `json:"externalTOSViolation"`
}

// stepMetadata is the per-step user metadata. It carries the two fields the raw
// blob does not: the per-output `hidden` flag and the job's seed.
type stepMetadata struct {
	// Output is the current per-blob metadata map, keyed by blob id.
	Output map[string]outputMeta `json:"output"`
	// Images is the LEGACY name for the same map (pre-rename workflows). The
	// site merges both with the new key winning per field; a workflow submitted
	// before the rename only has this one, so ignoring it would read `hidden`
	// as false for every output of an older workflow.
	Images map[string]outputMeta `json:"images"`
	Params struct {
		Seed *int64 `json:"seed"`
	} `json:"params"`
}

type outputMeta struct {
	Hidden bool `json:"hidden"`
}

// hiddenFor reports the effective `hidden` flag for a blob id, with the current
// key winning over the legacy one.
func (m stepMetadata) hiddenFor(id string) bool {
	if v, ok := m.Output[id]; ok {
		return v.Hidden
	}
	if v, ok := m.Images[id]; ok {
		return v.Hidden
	}
	return false
}

// Step is one workflow step.
type Step struct {
	Type     string       `json:"$type"`
	Name     string       `json:"name"`
	Status   string       `json:"status"`
	Metadata stepMetadata `json:"metadata"`
	Output   stepOutput   `json:"output"`
}

// failureReasons returns the step's server-supplied reasons, trimmed, with
// blank entries dropped. The words themselves are untouched.
// 🔴 IT DEDUPES, BECAUSE Workflow.FailureReasons DOES AND THE TWO ARE RENDERED
// SIDE BY SIDE. They were not consistent: a single step carrying ["A","A"]
// produced `the server reported: A; A` on the per-output line (which reads this)
// and a single `A` in the `workflows get` block (which reads FailureReasons,
// deduping across the whole workflow). Same payload, same screen, two answers.
// The de-duplication argument does not become weaker inside one step than across
// two, so it is applied here and FailureReasons inherits it.
//
// 🔴 "BLANK" MEANS NO PRINTABLE CONTENT, NOT JUST NO WHITESPACE. TrimSpace alone
// kept a reason made entirely of control bytes, which is representable for
// exactly the reason this file already argues a NUL is: the payload format
// permits it and TrimSpace does not treat it as space. The terminal renderer
// then strips those bytes and the user is shown
//
//   - out_1: not available (the server reported: )
//
// — an empty parenthetical that displaces, and is strictly less informative
// than, the categorical fallback it replaced. So a reason carrying no printable
// rune is dropped HERE, where "does this string say anything at all" is a
// question about content.
//
// This is NOT terminal sanitisation: safeTerm decides what is safe to WRITE to
// a terminal and stays in internal/cmd (`--json` never passes through either of
// them). This decides whether there is anything to say, which is true of any
// medium. 🔴 BUT THE TWO MUST AGREE ABOUT WHICH RUNES RENDER AS NOTHING, AND
// FOR ONE RELEASE THEY DID NOT — that is civitai/cli#393. This side used
// `unicode.IsControl`, which is Cc-only, so a reason made entirely of U+200B
// ZERO WIDTH SPACE counted as content, displaced the categorical fallback and
// rendered as the empty parenthetical above anyway. Both sides now ask
// `internal/saferune`, which is why it is a package and not a function.
//
// 🔴 It is emptiness, never meaning: item 13 forbids judging what a reason SAYS,
// and nothing here reads the words. A reason with one visible rune survives.
func (s Step) failureReasons() []string { return dedupeReasons(s.rawReasons()) }

// rawReasons is every server-written reason on one step, in wire order:
// `output.errors` then `output.message`. Both callers that dedupe a step's
// reasons build `raw` from it, so the two wire fields cannot be read in one
// place and forgotten in the other.
func (s Step) rawReasons() []string {
	if strings.TrimSpace(s.Output.Message) == "" {
		return s.Output.Errors
	}
	return append(append([]string(nil), s.Output.Errors...), s.Output.Message)
}

// ContentRefused reports that some step's provider refused the request's
// content (`output.externalTOSViolation`). Read off the flag, never the words.
func (w *Workflow) ContentRefused() bool {
	for _, st := range w.Steps {
		if st.Output.ExternalTOSViolation {
			return true
		}
	}
	return false
}

// dedupeReasons is THE rule for turning a server-supplied `errors` array into
// the reasons a renderer may show: trim, drop what says nothing, drop an EXACT
// repeat of a reason already collected, keep everything else in wire order and
// byte-for-byte.
//
// 🔴 IT IS ONE FUNCTION BECAUSE THERE IS ONE RULE, AND THE LAST TIME THERE WERE
// TWO COPIES THEY DISAGREED. Before #381 `Step.failureReasons` did not dedupe
// while `Workflow.FailureReasons` did, so one payload rendered `A; A` on the
// per-output line and a single `A` in the `workflows get` block — same screen,
// two answers. `workflows list` (civitai/cli#382) reads a DIFFERENT wire path
// (`steps[].errors`, a sibling of `output`, not `steps[].output.errors`) and
// would have been the third copy; it calls this instead.
//
// The three callers are Step.failureReasons and the two workflow-level
// FailureReasons — Workflow's and ListedWorkflow's.
//
// 🔴 THAT SENTENCE READ "The four callers are the two step types'
// failureReasons and the two workflow-level FailureReasons" until it was
// counted. There is ONE step-type failureReasons; no ListedStep.failureReasons
// has ever existed, because ListedWorkflow.FailureReasons reads `steps[].errors`
// inline rather than through a step method. It stayed green through every suite
// since it was written because nothing asserted on it. The set is now a
// bidirectional ledger — TestDedupeReasonsCallersAreLedgered — and each row
// names the wire field its array is built from.
//
// The workflow-level ones run it over every
// step's raw array at once, which is exactly per-step dedupe followed by
// cross-step dedupe: trimming, the emptiness drop and the exact-repeat drop are
// all order-preserving and idempotent.
//
// 🔴 It is emptiness, never meaning: item 13 forbids judging what a reason SAYS,
// and nothing here reads the words. A reason with one printable rune survives,
// and two reasons that differ at all are both kept — no normalising, no
// canonicalising, no classifying.
func dedupeReasons(raw []string) []string {
	var out []string
	seen := make(map[string]bool, len(raw))
	for _, e := range raw {
		t := strings.TrimSpace(e)
		if t == "" || !hasPrintableContent(t) || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// hasPrintableContent reports whether s would still say something once a
// renderer has removed the runes no terminal should receive — i.e. whether what
// survives is more than whitespace.
//
// It delegates rather than deciding, and the delegation IS the fix for
// civitai/cli#393: the answer has to be the complement of what safeTerm strips,
// and any local re-statement of that here is a second table that will drift
// from the first. See internal/saferune.
func hasPrintableContent(s string) bool { return saferune.HasVisibleContent(s) }

// FailureReasons returns every server-supplied reason on the workflow, in step
// order.
//
// 🔴 HOW SEVERAL STEPS ARE JOINED, because "print the first one" is the wrong
// answer and silently so. Every step's array is read and the entries are
// concatenated in step order, so a four-step workflow that failed for two
// different reasons reports both. The only entries dropped are blank ones and
// EXACT duplicates of a reason already collected — a run whose steps all died
// the same way repeats one string per step, and printing it four times adds no
// information while burying anything that differs. De-duplication compares the
// trimmed string byte-for-byte; it does not normalise, canonicalise or classify,
// so two reasons that differ at all are both kept (AGENTS.md item 13).
func (w *Workflow) FailureReasons() []string {
	var raw []string
	for _, st := range w.Steps {
		raw = append(raw, st.rawReasons()...)
	}
	return dedupeReasons(raw)
}

// reasonJoin is the ONE separator used when several server reasons have to share
// a single line. It lives here, next to FailureReasons, so the human renderer and
// the error messages cannot drift into two different join rules.
const reasonJoin = "; "

// joinReasons renders reasons as one line, or "" when there are none.
func joinReasons(reasons []string) string { return strings.Join(reasons, reasonJoin) }

// FailureReasonText renders every server-supplied reason as a single line, or ""
// when the workflow carries none. See FailureReasons for the join rule.
func (w *Workflow) FailureReasonText() string { return joinReasons(w.FailureReasons()) }

// blobs returns the step's outputs from whichever container the step populated.
func (s Step) blobs() []Blob {
	switch {
	case len(s.Output.Images) > 0:
		return s.Output.Images
	case len(s.Output.Blobs) > 0:
		return s.Output.Blobs
	case s.Output.Blob != nil:
		return []Blob{*s.Output.Blob}
	case s.Output.Video != nil || len(s.Output.AdditionalVideos) > 0:
		// Primary first, then the batch remainder — the site's order, which is
		// what makes {n} in an --out-name the same clip the site shows as n.
		var out []Blob
		if s.Output.Video != nil {
			out = append(out, *s.Output.Video)
		}
		return append(out, s.Output.AdditionalVideos...)
	}
	return nil
}

// Workflow is the orchestrator workflow as `orchestrator.getWorkflow` returns
// it. Only the fields the CLI reports on are modelled; the raw payload travels
// alongside for `--json`.
type Workflow struct {
	ID          string  `json:"id"`
	Status      string  `json:"status"`
	CreatedAt   string  `json:"createdAt"`
	StartedAt   *string `json:"startedAt"`
	CompletedAt *string `json:"completedAt"`
	Tags        []string
	Steps       []Step `json:"steps"`
	// Transactions is the orchestrator's own money record, passed through
	// untyped: its shape is orchestrator-owned and the CLI must not relabel it.
	Transactions json.RawMessage `json:"transactions,omitempty"`
	// Metadata carries the workflow-level record the SUBMIT persisted, which is
	// how a checkpoint substitution survives to be read back. `getWorkflow` is a
	// straight passthrough of the raw orchestrator workflow, so the key arrives
	// exactly as it was stored.
	//
	// 🔴 Read it via Substitutions(), not directly. This is the ONLY carrier once
	// the submit reply is gone — which is precisely the situation
	// `civitai generate --no-wait` creates by design.
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// Output is one workflow output with the two step-derived fields folded in.
type Output struct {
	Blob
	// StepName / StepStatus identify the producing step.
	StepName   string
	StepStatus string
	// Index is the blob's position within its step, which is what makes Seed
	// per-output rather than per-step.
	Index int
	// Hidden is the user's per-output "deleted" flag, read from the step
	// metadata (it is not on the blob).
	Hidden bool
	// Seed is the step's seed offset by Index, or nil when the step recorded
	// none.
	Seed *int64
	// StepErrors is the producing step's server-supplied failure reasons (may be
	// empty). It is per-STEP, not per-output: the orchestrator records the reason
	// beside the whole step's `images` array, so every output of a failed step
	// carries the same list. ExclusionReason is what turns it into a sentence.
	StepErrors []string
}

// Outputs flattens every step's outputs, folding in the step-derived `hidden`
// and `seed` fields. It applies NO filtering — see Deliverable.
func (w *Workflow) Outputs() []Output {
	var out []Output
	for _, st := range w.Steps {
		blobs := st.blobs()
		reasons := st.failureReasons()
		for i, b := range blobs {
			o := Output{
				Blob:       b,
				StepName:   st.Name,
				StepStatus: st.Status,
				Index:      i,
				Hidden:     st.Metadata.hiddenFor(b.ID),
				StepErrors: reasons,
			}
			if s := st.Metadata.Params.Seed; s != nil {
				v := *s + int64(i)
				o.Seed = &v
			}
			out = append(out, o)
		}
	}
	return out
}

// Deliverable reports whether an output is a real, fetchable result.
//
// 🔴 This is the site's own predicate, verbatim:
//
//	output.filter((x) => x.available && !x.blockedReason && !x.hidden)
//
// (civitai/civitai -> src/shared/orchestrator/workflow-data.ts:222,
// `succeededOutput`.) A `succeeded` workflow can legitimately contain outputs
// that are none of those things: moderation-blocked, not-yet-landed (the worker
// finished but the blob upload did not), or user-hidden. A caller that skips
// this reports success and silently writes fewer files than --quantity asked
// for, with no signal — which is why the CLI reports the excluded ones by REASON
// rather than just downloading what is left.
func Deliverable(o Output) bool {
	return o.Available && !hasBlockedReason(o) && !o.Hidden
}

func hasBlockedReason(o Output) bool {
	return o.BlockedReason != nil && strings.TrimSpace(*o.BlockedReason) != ""
}

// ExclusionReason returns why an output is NOT deliverable, or "" when it is.
// The reasons are checked in the same order the predicate ANDs them, so an
// output failing several reports the first — the one closest to the cause.
//
// 🔴 THE `!Available` BRANCH PREFERS THE SERVER'S OWN ACCOUNT (civitai/cli#367).
// Its generic parenthetical is what the CLI can say when nothing else is known;
// it was printed for every failure because the reason the orchestrator DOES
// record was being discarded at unmarshal. Where a reason is in hand it is
// substituted verbatim, and the generic sentence is not appended beside it — two
// explanations of one exclusion is one explanation too many. The other two
// branches are unchanged: a moderation block and a user deletion already carry
// their own specific cause, and a step-level failure reason does not explain
// either of them.
func ExclusionReason(o Output) string {
	switch {
	case !o.Available:
		if r := joinReasons(o.StepErrors); r != "" {
			return "not available (the server reported: " + r + ")"
		}
		return "not available (the job finished without producing a usable file)"
	case hasBlockedReason(o):
		return "blocked by moderation: " + strings.TrimSpace(*o.BlockedReason)
	case o.Hidden:
		return "hidden (you deleted this result on the website)"
	}
	return ""
}

// PartitionOutputs splits a workflow's outputs into the deliverable ones and the
// excluded ones, so a caller can report BOTH rather than quietly shipping the
// remainder.
func PartitionOutputs(w *Workflow) (kept, excluded []Output) {
	for _, o := range w.Outputs() {
		if Deliverable(o) {
			kept = append(kept, o)
		} else {
			excluded = append(excluded, o)
		}
	}
	return kept, excluded
}

// GetWorkflow reads one workflow by id. It is a READ — it spends nothing.
//
// It returns the decoded workflow AND the raw unwrapped payload, so a `--json`
// surface can pass through server fields this struct does not model.
func (c *Client) GetWorkflow(ctx context.Context, workflowID string) (*Workflow, json.RawMessage, error) {
	id := strings.TrimSpace(workflowID)
	if id == "" {
		return nil, nil, fmt.Errorf("a workflow id is required")
	}
	inputJSON, err := json.Marshal(struct {
		JSON struct {
			WorkflowID string `json:"workflowId"`
		} `json:"json"`
	}{JSON: struct {
		WorkflowID string `json:"workflowId"`
	}{WorkflowID: id}})
	if err != nil {
		return nil, nil, err
	}
	q := url.Values{}
	q.Set("input", string(inputJSON))
	reqURL := c.BaseURL + GetWorkflowPath + "?" + q.Encode()

	build := func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	}
	status, raw, err := c.authedDo(ctx, build)
	if err != nil {
		return nil, nil, err
	}
	if status != http.StatusOK {
		return nil, nil, generateError("getWorkflow", status, raw)
	}
	payload, err := unwrapTRPC("orchestrator.getWorkflow", raw)
	if err != nil {
		return nil, nil, err
	}
	var out Workflow
	if err := json.Unmarshal(payload, &out); err != nil {
		// A workflow's outputs carry blob URLs, which can be signed read
		// URLs: report the payload's size, never the payload.
		return nil, nil, redact.CredentialBodyError("unexpected orchestrator.getWorkflow payload", payload, err)
	}
	if out.ID == "" {
		// The orchestrator's id field is nullable; fall back to what was asked
		// for so downstream output never renders an empty handle.
		out.ID = id
	}
	return &out, payload, nil
}

// StatusOf returns an APIError's HTTP status, or 0 when err is not one. It backs
// the poll loop's 429/5xx retry decision without re-parsing message text.
func StatusOf(err error) int {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status
	}
	return 0
}
