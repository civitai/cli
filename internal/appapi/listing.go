package appapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/civitai/cli/internal/redact"
	"github.com/civitai/cli/pkg/civitai"
)

// App Store Listing MEDIA client (civitai/cli #186). These are AUTHED tRPC calls
// against the `appListings.*` router — the CLI's SCOPED OAuth token reaches them
// because civitai/civitai #3472 annotated each with
// `requiredScope: AppBlocksSubmit` (a bit the `civitai login` token carries).
//
// Queries (GET) send `?input={"json":<input>}`; mutations (POST) send a JSON body
// `{"json":<input>}`. The success envelope is `{result:{data:{json:<result>}}}`.
// Mirrors the existing `blocks.*` plumbing in appblocks.go.

// ImageUploadPath mints a presigned PUT URL for a full-resolution asset
// (cover / screenshot). Bearer-authed; returns {id, uploadURL}. The `id` (a
// uuid) is the key persistAssetImage stores.
const ImageUploadPath = "/api/v1/image-upload"

// The listing-media routes. Each one carries its own listingOp — see the
// listingRoute doc for why the classification cannot live at the call site.
var (
	// Reads. Note getMyListingForEdit has a server-side shadow-revision side
	// effect (see GetMyListingForEdit); it is still a read from the caller's
	// point of view — the user asked to look, not to change.
	trpcGetMyListingForApp   = listingRoute{"/api/trpc/appListings.getMyListingForApp", listingOpRead}
	trpcGetMyListingForEdit  = listingRoute{"/api/trpc/appListings.getMyListingForEdit", listingOpRead}
	trpcGetAssetScanStatuses = listingRoute{"/api/trpc/appListings.getAssetScanStatuses", listingOpRead}
	// listMine is the read behind `civitai app doctor`: every listing the caller
	// owns OR holds an accepted editor seat on, each carrying `problems[]`.
	// Unlike getMyListingForEdit it has NO server-side side effect — it opens no
	// shadow revision — which is what makes `doctor` safe to run in a loop.
	//
	// `civitai app listing set-text` is the second consumer, reading it for ONE
	// bit: the listing KIND, which decides whether the text it is about to write
	// has an author surface at all.
	//
	// 🔴 ONE DECLARATION, AND IT LIVES WITH THE READS. Both commands added this
	// route independently on separate branches, and git merged BOTH into this
	// var block without reporting a conflict — a duplicate `var`, caught only by
	// the compiler. The other copy had drifted into the CHANGES section, where a
	// pure read does not belong and where its op would eventually be misread.
	trpcListMine = listingRoute{"/api/trpc/appListings.listMine", listingOpRead}

	// 🔴 INGEST, not change — and both are POSTs, which is exactly why the verb
	// is not the answer. Each creates an Image row and touches NO listing;
	// setIcon/setCover/addScreenshot is what attaches it. `imageUploadRoute` is
	// step 1 of the same user action `trpcPersistAssetImage` ends, so the two
	// must tell one story.
	imageUploadRoute           = listingRoute{ImageUploadPath, listingOpIngest}
	trpcIngestAssetFromDataURI = listingRoute{"/api/trpc/appListings.ingestAssetFromDataUri", listingOpIngest}
	trpcPersistAssetImage      = listingRoute{"/api/trpc/appListings.persistAssetImage", listingOpIngest}

	// Changes: these write the listing (or its shadow revision), so a rejection
	// may have PARTIALLY applied and must never be worded as "nothing changed".
	// The SCALAR text write behind `civitai app listing set-text`. A change like
	// any other: it writes the listing row, so a rejection may have partially
	// applied and must never be worded as "nothing changed".
	trpcUpdateListing = listingRoute{"/api/trpc/appListings.updateListing", listingOpChange}

	trpcSetIcon  = listingRoute{"/api/trpc/appListings.setIcon", listingOpChange}
	trpcSetCover = listingRoute{"/api/trpc/appListings.setCover", listingOpChange}
	// The civitai.red-only icon / cover override (one proc, a `slot` and an
	// `imageId` that is null to clear) — `set-icon|set-cover --red`, `clear-red`.
	trpcSetRedMedia           = listingRoute{"/api/trpc/appListings.setRedMedia", listingOpChange}
	trpcAddScreenshot         = listingRoute{"/api/trpc/appListings.addScreenshot", listingOpChange}
	trpcRemoveScreenshot      = listingRoute{"/api/trpc/appListings.removeScreenshot", listingOpChange}
	trpcReorderScreenshots    = listingRoute{"/api/trpc/appListings.reorderScreenshots", listingOpChange}
	trpcBeginListingRevision  = listingRoute{"/api/trpc/appListings.beginListingRevision", listingOpChange}
	trpcSubmitListingRevision = listingRoute{"/api/trpc/appListings.submitListingRevision", listingOpChange}
)

// ListingRef is the result of getMyListingForApp — the entry read that resolves
// an app's backing AppListing + its lifecycle status.
//
// 🔴 IT DELIBERATELY DOES NOT DECODE `editTargetId`, and civitai/cli#430's own
// suggested fix was to add it — so this is the field a reader arrives here
// intending to write. The server does send it on an approved listing, naming the
// shadow that edits must target, but it has been OBSERVED EXACTLY ONCE (in that
// issue's manual tRPC read) and adding it would give this CLI a FOURTH way to
// name an edit target beside `AppListingID`, `ListingEditView.ShadowID` and
// `BeginListingRevision`'s return. The commands that need the shadow call
// `BeginListingRevision` — idempotent, already the attach path's mechanism, and
// unambiguous about what it returns. Decoding `editTargetId` is a reasonable
// LATER optimisation (one fewer round-trip); it is not a prerequisite for
// anything, and it should not arrive as a side effect of some other change.
//
// 🔴 RE-ASKED AND RE-REFUSED BY civitai/cli#447, the `app listing status --json`
// payload — the surface with the strongest claim on it, since the issue asked
// for the field BY NAME. That payload emits `parentId` and `shadowId`, which
// this CLI really reads, and says in its own doc comment and in the README that
// `editTargetId` is absent because reporting an id the server did not hand it
// on that call would be a guess. So the refusal now has a user-visible
// consequence: adding the decode means adding the field there too.
type ListingRef struct {
	AppListingID       string `json:"appListingId"`
	Status             string `json:"status"` // draft|pending|approved|rejected|removed
	ContentRating      string `json:"contentRating"`
	HasPendingRevision bool   `json:"hasPendingRevision"`
	// ShadowID is the OPEN revision draft on an approved parent, or nil.
	//
	// 🔴 DECODED BECAUSE A CORRECTNESS CLAIM DEPENDS ON IT, and it is the field
	// whose absence made `app listing set-text`'s overwrite warning unable to
	// fire in the one state it exists for. `HasPendingRevision` is a
	// `appListingPublishRequest.findFirst({status:'pending'})` — it means
	// SUBMITTED, not "a shadow exists" (offsite-listing.service.ts:1968-1971).
	// An open-but-unsubmitted shadow — which `rm-screenshot`, `set-icon`,
	// `set-cover` and `add-screenshot` all mint lazily and deliberately leave
	// unsubmitted — reports `hasPendingRevision: false`, so a warning gated on
	// that flag alone stays silent in exactly the window it was written for.
	//
	// 🔴 IT IS SIDE-EFFECT-FREE, which is the whole reason this is the right
	// field. The server resolves it with `dbWrite.appListing.findFirst({where:
	// {revisionOfId: listing.id}})` — a READ, no create (`:1975-1993`), under a
	// comment that says so ("WITHOUT creating one"). That is what distinguishes
	// it from `getMyListingForEdit`, which idempotently OPENS a shadow and so
	// cannot be used to check for one.
	//
	// 🔴 `editTargetId` IS STILL NOT DECODED, and that refusal is re-argued
	// rather than inherited. It was declined for `app listing status --json`
	// (civitai/cli#447) on the grounds that it would be a FOURTH way to NAME an
	// edit target beside AppListingID, ShadowID and BeginListingRevision's
	// return — an ergonomics argument about id spaces. Nothing here needs to
	// name a target: this CLI writes the PARENT and only needs to know whether a
	// shadow EXISTS, which `shadowId` answers on its own. `editTargetId` equals
	// the parent id when there is no shadow and the shadow id when there is, so
	// it carries no bit `shadowId` does not. The #447 refusal therefore stands on
	// its own terms and is not load-bearing for this correctness claim.
	ShadowID *string `json:"shadowId"`
}

// ListingAsset mirrors ListingEditAsset ({imageId, url}); a nil/zero imageId +
// empty url means the slot is unset.
type ListingAsset struct {
	ImageID *int    `json:"imageId"`
	URL     *string `json:"url"`
}

// Present reports whether the asset slot is populated.
func (a ListingAsset) Present() bool { return a.ImageID != nil && *a.ImageID > 0 }

// ListingScreenshot mirrors ListingEditScreenshot.
type ListingScreenshot struct {
	ID      string  `json:"id"`
	ImageID *int    `json:"imageId"`
	URL     *string `json:"url"`
	Caption *string `json:"caption"`
	Order   int     `json:"order"`
}

// ListingEditView mirrors getMyListingForEdit's result (the subset the CLI reads
// to render `status` + the trailing floor line). For an APPROVED parent the
// server resolves the media from the in-flight shadow revision (an idempotent
// begin), so the assets reflect the pending revision, not the live listing.
//
// 🔴 THAT SHADOW IS SEEDED FROM THE LIVE LISTING, NOT EMPTY — measured
// 2026-08-12 against an approved listing whose shadow this very read had just
// opened: it reported the live icon and cover ids, not two empty slots. The CLI
// depends on it. `reportStagedBelowFloor` (#400) decides whether the publish
// floor is met by reading THIS view, so an empty-seeded shadow would make every
// live listing look below-floor and would route a genuine rejection down the
// "this is only the floor" path. The same read also reported
// `hasPendingRevision: false` while that shadow existed, so the flag means
// SUBMITTED, not "a shadow exists".
type ListingEditView struct {
	ParentID           string  `json:"parentId"`
	Slug               string  `json:"slug"`
	Status             string  `json:"status"`
	HasPendingRevision bool    `json:"hasPendingRevision"`
	ShadowID           *string `json:"shadowId"`
	Assets             struct {
		Icon        ListingAsset        `json:"icon"`
		Cover       ListingAsset        `json:"cover"`
		Screenshots []ListingScreenshot `json:"screenshots"`
	} `json:"assets"`
	// RedMedia is the civitai.red-only icon / cover override of the SAME edit
	// target as Assets (the shadow revision on a live listing). It is read here,
	// from the OWNER-ONLY edit view, and nowhere else: the public
	// `GET /api/v1/apps/<slug>` detail never carries an override slot. The CLI
	// reads it only to confirm, by image id, that a `--red` attach landed.
	//
	// Available is the server's `redMedia.available`: false while this
	// environment has no override slots (a write would be refused). A POINTER on
	// purpose: nil is a server that predates the flag, which must NOT read as
	// "unavailable" — only an explicit false does.
	RedMedia struct {
		Available *bool        `json:"available"`
		Icon      ListingAsset `json:"icon"`
		Cover     ListingAsset `json:"cover"`
	} `json:"redMedia"`
}

// ErrRedSlotsUnavailable reports that the civitai.red-only icon / cover override
// slots do not exist on the Civitai environment the CLI is talking to (the
// server's columns for them are not applied there yet). It is a rollout limit of
// that environment, never a property of the author's image, so no image advice
// may be attached to it. Two sources produce it: setRedMedia's refusal (see
// listingError) and an edit view reporting `redMedia.available: false`.
var ErrRedSlotsUnavailable = errors.New("a civitai.red-only icon or cover is not available on this Civitai environment yet — this is a platform rollout limit, not a problem with your image, and the override was not written; the listing keeps showing its own icon and cover everywhere")

// redSlotsUnavailablePrefix is the stable head of the server's
// RED_SLOTS_UNAVAILABLE_MESSAGE (civitai/civitai#6343,
// src/shared/constants/listing-media-split.constants.ts). The wire carries NO
// distinct code for it — the server throws a plain TRPCError BAD_REQUEST with
// that message — so, as with isModeratorTakedownMsg, the message is the only
// discriminator. Only the clause naming the slots and "not available" is
// matched; the trailing sentence ("The listing shows its own icon …") is prose
// the server may reword, so it is deliberately not part of the match.
const redSlotsUnavailablePrefix = "A civitai.red-only icon or cover is not available"

func isRedSlotsUnavailableMsg(msg string) bool {
	return strings.HasPrefix(strings.TrimSpace(msg), redSlotsUnavailablePrefix)
}

// AttachResult is the (loosely-parsed) union result of setIcon/setCover/
// addScreenshot.
//
// 🔴 `ScanPending` is LOAD-BEARING, not diagnostic. Since issue #270 the CLI
// attaches BEFORE polling the scan (the server validates geometry/aspect/MIME/
// bytes at attach), so this flag is what tells it whether a poll is still owed.
// The server sets `scanPending: true` only on the still-scanning branch of
// `loadValidatedImage` and OMITS the key once `ingestion == Scanned` — so absent
// and false mean the same thing here, "the server already saw a clean scan", and
// a plain bool is the honest shape.
//
// `Status == "pending"` is the legacy `allowPending: false` variant and means
// NOTHING was written; the live listing-media procs never return it.
type AttachResult struct {
	Status  string `json:"status"`
	IconID  *int   `json:"iconId,omitempty"`
	CoverID *int   `json:"coverId,omitempty"`
	// ImageID is setRedMedia's echo: the image now in the slot written (absent
	// with status "cleared"). The echoed `slot` is not decoded — nothing reads it.
	ImageID     *int   `json:"imageId,omitempty"`
	ID          string `json:"id,omitempty"` // screenshot id
	Order       *int   `json:"order,omitempty"`
	ScanPending bool   `json:"scanPending,omitempty"`
}

// ScanStatus is a per-image scan state (getAssetScanStatuses).
type ScanStatus struct {
	ImageID int    `json:"imageId"`
	Status  string `json:"status"` // "scanned" | "blocked" | "pending"
}

// MarketplaceCategories is the App Blocks marketplace category vocabulary, in
// the server's own declaration order.
//
// 🔴 IT IS A MIRROR OF A SERVER CONSTANT, AND THE COLUMN IT FEEDS IS FREE TEXT.
// The authority is `MARKETPLACE_CATEGORIES` in
// `<civitai>/src/server/services/blocks/marketplace-categories.constants.ts`,
// re-read at origin/main on 2026-08-24. There is NO Postgres enum and NO CHECK
// constraint — the doc comment on that constant says so explicitly ("Stored in
// the FREE-TEXT column … so adding a category is a ONE-LINE edit here with NO
// migration"). What actually rejects a bad value is a `z.enum` at the schema
// boundary, i.e. a 400 with a server message.
//
// So this copy exists to turn that 400 into a local refusal that PRINTS THE
// ALLOWED VALUES, which the server's message does not. Being a mirror it can go
// stale in one direction only: the server GAINING a category, which this CLI
// would then refuse locally. That is the safe direction (a wrong refusal names
// the list, so the user can see what the CLI believes), and it is why the
// refusal says where the list came from rather than presenting itself as the
// authority.
var MarketplaceCategories = []string{
	"generation",
	"games",
	"utility",
	"discovery",
	"moderation",
	"analytics",
	"other",
}

// Field-length bounds enforced by `updateListingSchema` server-side. Mirrored so
// the CLI can refuse locally and name the limit, rather than spending a round
// trip to be told a number the user cannot see.
const (
	MaxTaglineRunes     = 140
	MaxDescriptionRunes = 2000
)

// ListingTextPatch is a scalar text edit. Each field is a TRI-STATE and the
// distinction is on the wire, not a nicety:
//
//	nil            — omitted. The server leaves the column untouched.
//	pointer to ""  — an explicit empty string. LEGAL for tagline/description
//	                 (neither carries a `.min()`), and DISTINCT from null.
//	Clear<field>   — an explicit JSON null, which CLEARS the column.
//
// 🔴 "SET EMPTY" AND "CLEAR" ARE DIFFERENT SERVER STATES and the CLI must be
// able to express both, or one of them becomes unreachable through this tool.
// They are separate fields here rather than a magic sentinel string, because a
// sentinel is a value a user can legitimately want to store.
type ListingTextPatch struct {
	Tagline     *string
	Description *string
	Category    *string

	ClearTagline     bool
	ClearDescription bool
	ClearCategory    bool
}

// Empty reports whether the patch would send no field at all. The server's own
// schema refines that at least one key is present and 400s otherwise; this lets
// the CLI refuse it as a usage error instead, before any request.
func (p ListingTextPatch) Empty() bool {
	return p.Tagline == nil && p.Description == nil && p.Category == nil &&
		!p.ClearTagline && !p.ClearDescription && !p.ClearCategory
}

// wire renders the patch as the JSON object `updateListingSchema.patch` expects:
// an ABSENT key means untouched, an explicit null clears, a string sets.
//
// 🔴 A `map[string]any` RATHER THAN A STRUCT WITH `omitempty`. `omitempty` drops
// an empty string, which is exactly the value that must survive — it would make
// `--tagline ""` indistinguishable from omitting the flag, silently turning a
// deliberate edit into a no-op. Building the map explicitly is what keeps the
// three states three.
func (p ListingTextPatch) wire() map[string]any {
	out := map[string]any{}
	if p.Tagline != nil {
		out["tagline"] = *p.Tagline
	}
	if p.ClearTagline {
		out["tagline"] = nil
	}
	if p.Description != nil {
		out["description"] = *p.Description
	}
	if p.ClearDescription {
		out["description"] = nil
	}
	if p.Category != nil {
		out["category"] = *p.Category
	}
	if p.ClearCategory {
		out["category"] = nil
	}
	return out
}

// ListingPatch is what UpdateListing sends as `patch`. One proc, one patch
// object — but MORE THAN ONE PATCH TYPE, and that is the whole point.
//
// 🔴 A CLOSED INTERFACE (its methods are unexported), SO THE TYPE SYSTEM ENFORCES
// WHICH COMMAND MAY SEND WHICH FIELD. `sourceRepoUrl` is in the server's
// `MATERIAL_PATCH_FIELDS`; the text fields are not. On an APPROVED listing the
// server writes the FULL patch — material AND trivial — to a shadow revision as
// soon as ANY material field differs
// (`<civitai>/src/server/services/blocks/offsite-listing.service.ts:1318-1339`,
// whose own comment reads "the FULL patch (material + trivial) is written to the
// shadow"). So one patch carrying both a tagline and a source-repo change would
// stop the TAGLINE applying in place — silently converting a live edit into one
// that waits on a moderator.
//
// 🔴 WHAT THE CLOSED INTERFACE ACTUALLY BUYS, STATED HONESTLY. It stops another
// PACKAGE implementing ListingPatch. It does NOT stop this package widening
// `ListingTextPatch` — an audit built exactly that mutant (add `SourceRepoURL`,
// wire it, hang a `--source-repo` flag off `set-text`) and it compiled with the
// whole suite green. An earlier version of this comment claimed the separation
// was "a property of the program" rather than "a sentence about today's code";
// that was wrong in the direction that matters, because it discouraged writing
// the guard.
//
// The property is enforced by a FIELD LEDGER instead — see
// listing_patch_ledger_test.go, which fails when either patch type's field set
// grows or shrinks, and when their wire keys overlap.
type ListingPatch interface {
	wire() map[string]any
	// Empty reports whether the patch would send no field at all. The server's
	// own schema refines that at least one key is present and 400s otherwise, so
	// a caller can refuse it as a usage error before any request.
	//
	// ⚠ IT IS ON THE INTERFACE, NOT NECESSARILY ON EVERY CALLER'S PATH.
	// `set-text` builds its patch field by field and calls this at the end;
	// `set-source-repo` decides from its own flags — a switch whose
	// nothing-was-passed arm refuses first — so the empty patch is unreachable
	// there and this method is never called on it. That is fine, and it is
	// recorded because "the interface has it" reads like "every command checks
	// it", which is the description-wider-than-implementation shape.
	Empty() bool
}

// ListingSourceRepoPatch edits an OFF-SITE listing's public source-repository
// link (`sourceRepoUrl`) — the "this app is open source, here is the code" row
// on the store detail page.
//
// Two states, matching the server's nullable-optional field: omitted leaves the
// column untouched, an explicit null clears it. There is deliberately NO
// "set empty" third state, unlike the text fields — the server's
// `updateListingPatchSchema` bounds this one `z.string().min(1)`, so `""` is not
// a legal value and offering it would only buy a 400.
type ListingSourceRepoPatch struct {
	// URL sets the link. nil means "not setting it".
	URL *string
	// Clear sends an explicit JSON null, removing the link from the listing.
	Clear bool
}

// Empty reports whether the patch would send no field at all.
func (p ListingSourceRepoPatch) Empty() bool { return p.URL == nil && !p.Clear }

// wire renders the patch for `updateListingSchema.patch`.
//
// 🔴 THE URL IS SENT VERBATIM AND IS NOT VALIDATED HERE. The authority is
// `validateRepositoryUrl` in
// `<civitai>/src/server/schema/blocks/external-app.schema.ts`, and this CLI
// already carries ONE coarse mirror of that rule — the `repository` `pattern` in
// the vendored manifest schema — which is MEASURABLY wrong in both directions:
// it accepts seven values the server refuses (a segment starting `-`, a bare
// `.git`, a percent-escape, a non-ASCII character …) and rejects at least one it
// accepts (`https://GITHUB.COM/o/r/` — the server compares a lower-cased
// `URL.hostname` while the pattern is case-sensitive). A SECOND copy here would
// be a second thing to be wrong, on a path where the server answers
// authoritatively anyway, so its message is surfaced rather than pre-empted.
func (p ListingSourceRepoPatch) wire() map[string]any {
	out := map[string]any{}
	if p.URL != nil {
		out["sourceRepoUrl"] = *p.URL
	}
	if p.Clear {
		out["sourceRepoUrl"] = nil
	}
	return out
}

// ListingKindOnsite is the kind whose listing COPY is manifest-governed.
//
// 🔴 AN ONSITE LISTING'S TEXT HAS NO AUTHOR SURFACE BUT THE MANIFEST. The
// `(3b-sync)` re-sync in
// `<civitai>/src/server/services/blocks/publish-request.service.ts:2742-2800`
// overwrites `name`/`tagline`/`description`/`category` from
// `buildListingScalarSync` at THREE points, not one — draft mint (`:1307`), the
// FIRST approve (`:2682`), and the `(3b-sync)` subsequent-version approve
// (`:2792`, scoped `where: {appBlockId, kind: 'onsite'}`). An earlier version of
// this note cited only the third and understated the hazard. Its own comment states the premise:
// those fields "have NO author surface other than the manifest". `category` is
// worse than the other three — it is written from `AppBlock.category`, which is
// null unless a moderator curated one, so a set value is CLEARED at the next
// approve. Read at origin/main, 2026-08-24.
const ListingKindOnsite = "onsite"

// UpdateListingResult mirrors updateListing's result. `RequiresReview` and
// `ShadowID` describe the branch the SERVER took.
//
// 🔴 FOR A TEXT-ONLY PATCH THESE ARE ALWAYS `false` AND `nil`, AND THEY ARE
// DECODED ANYWAY. `patchHasMaterialChange` iterates MATERIAL_PATCH_FIELDS —
// `externalUrl`, `name`, `contentRating`, `sourceRepoUrl` — and it is a DIFF, not
// a presence check: an omitted field is skipped, so a patch carrying only
// tagline/description/category can never reach the staging branch and always
// applies in place, on an approved listing as much as on a draft. (Verified at
// `<civitai>/src/server/services/blocks/offsite-listing.service.ts:732` and
// `:849-889`, origin/main, 2026-08-24.)
//
// They are decoded so the CLI REPORTS what the server did rather than asserting
// what it believes the server does. If that field set ever widens to include one
// of these three, this command starts staging revisions — and the caller will
// say so, instead of printing a success line that has become false.
type UpdateListingResult struct {
	RequiresReview bool    `json:"requiresReview"`
	ShadowID       *string `json:"shadowId"`
}

// UpdateListing writes the listing's scalar fields.
//
// 🔴 IT TARGETS THE TOP-LEVEL LISTING AND THE SERVER REFUSES A SHADOW ID
// (`revisionOfId != null` -> INVALID_REVISION, surfaced as a 400). The sibling
// proc `updateRevisionDraft` is the one that writes a shadow, and this CLI
// deliberately does NOT call it — for a MATERIAL field the server opens the
// shadow ITSELF (`beginListingRevision`, then writes the patch to the shadow id)
// and reports it back in `requiresReview`/`shadowId`. Calling the shadow proc
// directly would be a second way to do the same thing, and the caller would have
// to guess in advance which branch the server was going to take.
//
// 🔴 THE PATCH IS AN INTERFACE, NOT A STRUCT. See ListingPatch: the text fields
// and `sourceRepoUrl` must not travel in one patch, because the server stages
// the WHOLE patch on a shadow when any material field changes.
func (c *Client) UpdateListing(ctx context.Context, listingID string, patch ListingPatch) (*UpdateListingResult, error) {
	var out UpdateListingResult
	in := map[string]any{"listingId": listingID, "patch": patch.wire()}
	if err := c.trpcMutation(ctx, trpcUpdateListing, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Severity values carried by ListingProblem.Severity. They are the SERVER's
// vocabulary (`ListingProblemSeverity` in
// civitai:src/server/services/blocks/listing-problems.ts), reproduced here as
// constants so the CLI compares against one spelling rather than a literal at
// each site.
//
// 🔴 THE CLI DOES NOT RE-DERIVE SEVERITY FROM THE CODE, and that is deliberate.
// `computeListingProblems` owns which codes are blocking; a second table here
// would be the two-copies-of-one-predicate shape that this repo keeps finding
// wrong at N-1 sites. So an UNKNOWN severity string is neither promoted to
// blocking nor silently dropped — see doctorIsBlocking in
// internal/cmd/app_doctor.go for what the command does with one.
const (
	SeverityBlocking = "blocking"
	SeverityAdvisory = "advisory"
)

// ListingProblem is one row of a listing's completeness advisory, exactly as
// `computeListingProblems` emits it: a stable `code`, a human `label` the SERVER
// writes, and a `severity`.
//
// 🔴 `Label` IS THE SERVER'S SENTENCE AND THE CLI DOES NOT REWRITE IT. For
// `blocked-media` and `scanning-media` the label is the only place the affected
// asset KIND appears — the code itself is kind-less ("Replace the blocked icon
// before it can publish"). A CLI-side label table would therefore lose the one
// fact those two codes carry.
type ListingProblem struct {
	Code     string `json:"code"`
	Label    string `json:"label"`
	Severity string `json:"severity"`
}

// MyListing is one row of appListings.listMine — a listing the caller OWNS or
// holds an ACCEPTED editor seat on.
//
// 🔴 IT IS NOT A SUBMISSIONS ROW. `GET /api/v1/blocks/submissions` (what `app
// status` reads) is scoped to what the caller SUBMITTED, so a listing acquired
// by ownership transfer is invisible there to its new owner and a collaborator
// who submitted nothing sees none at all. This read is scoped by ownership ∪
// accepted seats, which is why `app doctor` uses it and not the submissions
// route.
//
// Only the fields with a CONSUMER are decoded — `app doctor` renders most of
// them and `app listing set-text` reads `kind` for its gate. The server also
// sends `capabilities`, `iconUrl`, `coverUrl`, `updatedAt` and
// `lastModerationAction`; adding one here is a decision to use it, not a
// formality. (This list named `kind` as undecoded until the field was added
// directly above it — a doc going stale against the struct it introduces.)
type MyListing struct {
	AppListingID string `json:"appListingId"`
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	// Status is the listing lifecycle: draft|pending|approved|rejected|removed.
	Status string `json:"status"`
	// Role is "owner" or "editor" — an accepted collaborator seat.
	Role string `json:"role"`
	// Kind is "onsite" or "offsite", and it decides WHO OWNS THE TEXT.
	//
	// 🔴 IT IS DECODED BECAUSE THE REMEDY DEPENDS ON IT, not for completeness.
	// An ONSITE listing's name/tagline/description/category are MANIFEST-governed
	// and have no author surface other than `block.manifest.json`: on every
	// subsequent-version moderator approve, the `(3b-sync)` re-sync in
	// `<civitai>/src/server/services/blocks/publish-request.service.ts:2742-2800`
	// overwrites all four from `buildListingScalarSync`, scoped `kind: 'onsite'`.
	// So telling an onsite author to edit those fields anywhere but the manifest
	// is advice whose effect the platform reverts. Verified at origin/main,
	// 2026-08-24.
	Kind string `json:"kind"`
	// AppBlockID is null for an OFF-SITE listing, and for an on-site app whose
	// first version has not been approved yet. Legitimately absent, not missing.
	AppBlockID *string `json:"appBlockId"`
	// Problems is never null on a current server — an all-complete listing sends
	// `[]`. A nil slice here therefore reads the same as an empty one and no
	// caller has to tell them apart.
	Problems []ListingProblem `json:"problems"`
}

// ListMineCap is the server's hard ceiling on a `listMine` page
// (`MY_APP_LISTINGS_LIMIT` in
// `<civitai>/src/server/services/blocks/app-access.service.ts:1242`, read at
// origin/release 2026-08-25).
//
// 🔴 THE ROUTE OFFERS NO CURSOR, NO TOTAL AND NO `hasMore`, and it orders
// `serialId desc` then `take: limit` — so past the cap the OLDEST listings are
// dropped with nothing on the wire to say so. That is exactly the shape
// `appapi.ListSubmissionsCap` exists for on the sibling read, whose own comment
// names the failure: "silently reporting a truncated list as complete".
const ListMineCap = 200

// ListMyListings reads every listing the caller owns or holds an accepted editor
// seat on, each with its completeness `problems[]`.
//
// The proc takes NO input (see trpcQuery's nil-input note). It is a pure read:
// unlike GetMyListingForEdit it opens no shadow revision, so it is safe to poll.
//
// 🔴 An empty result is a REAL answer — "you can work on no listings" — and is
// returned as an empty slice with a nil error. It is not a 404: the server
// answers `[]` for a caller with the author flag and nothing to show.
func (c *Client) ListMyListings(ctx context.Context) ([]MyListing, error) {
	var out []MyListing
	if err := c.trpcQuery(ctx, trpcListMine, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SubmitRevisionResult mirrors submitListingRevision's result.
type SubmitRevisionResult struct {
	PublishRequestID string `json:"publishRequestId"`
	ShadowID         string `json:"shadowId"`
	Slug             string `json:"slug"`
}

// trpcQuery issues a tRPC GET query and decodes result.data.json into out.
//
// 🔴 A nil `input` sends NO `?input=` parameter at all, and that is not the same
// wire request as `?input={"json":null}`. A tRPC procedure declared with no
// `.input()` schema (appListings.listMine is the one such route this client
// speaks) parses whatever arrives; sending an explicit null is a value the
// server never has to accept, and the CLI has no reason to make it. Omitting the
// key is what the tRPC client itself does for an input-less query.
func (c *Client) trpcQuery(ctx context.Context, route listingRoute, input any, out any) error {
	reqURL := c.BaseURL + route.path
	if input != nil {
		inputJSON, err := json.Marshal(map[string]any{"json": input})
		if err != nil {
			return err
		}
		q := url.Values{}
		q.Set("input", string(inputJSON))
		reqURL += "?" + q.Encode()
	}
	build := func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	}
	status, raw, err := c.authedDo(ctx, build)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return listingError(status, raw, route)
	}
	return decodeTRPCData(raw, out, route)
}

// trpcMutation issues a tRPC POST mutation and decodes result.data.json into out
// (out may be nil to ignore the result).
func (c *Client) trpcMutation(ctx context.Context, route listingRoute, input any, out any) error {
	body, err := json.Marshal(map[string]any{"json": input})
	if err != nil {
		return err
	}
	build := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+route.path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}
	status, raw, err := c.authedDo(ctx, build)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return listingError(status, raw, route)
	}
	if out == nil {
		return nil
	}
	return decodeTRPCData(raw, out, route)
}

// decodeTRPCData pulls result.data.json out of a tRPC success envelope.
func decodeTRPCData(raw []byte, out any, route listingRoute) error {
	var env struct {
		Result struct {
			Data struct {
				JSON json.RawMessage `json:"json"`
			} `json:"data"`
		} `json:"result"`
	}
	// Neither failure shows the body: it is unbounded, can carry ESC/newline
	// bytes that rewrite the terminal, and a body this code could not read is
	// not known to be free of credentials. Route, size and the decode reason are
	// what is reported.
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Result.Data.JSON) == 0 {
		if err == nil {
			err = errNoTRPCPayload
		}
		return redact.CredentialBodyError("unexpected "+route.name()+" response", raw, err)
	}
	if err := json.Unmarshal(env.Result.Data.JSON, out); err != nil {
		return redact.CredentialBodyError("unexpected "+route.name()+" payload", env.Result.Data.JSON, err)
	}
	return nil
}

// errNoTRPCPayload is the reason given for a tRPC envelope that decoded but
// carried no usable result.data.json.
var errNoTRPCPayload = errors.New("no result.data.json payload")

// GetMyListingForApp resolves the caller's own listing to an AppListing id +
// lifecycle status, by its backing appBlockId and/or its slug. At least one must
// be non-empty (the server enforces the same rule) — pass BOTH when known.
//
// 🔴 The SLUG path is what reaches a PRE-APPROVAL DRAFT. A first-version app has no
// backing AppBlock while it is pending review, so its draft listing (minted at
// `civitai app submit`) has `appBlockId = NULL` and there is no appBlockId to send:
// resolving by appBlockId alone can never see it. That is the whole reason listing
// media is settable while pending — and it is a fact about which SELECTOR this client
// holds, not about how wide the server's slug arm is. The scope of that arm has
// already moved once (civitai/civitai#3989) and is stated in ONE place, next to the
// caller that depends on it: see `resolveListing` in `internal/cmd/app_listing.go`,
// and civitai/cli#424 for the over-general claim this replaced.
//
// NOT_FOUND (404) means no listing row exists for the app at all.
func (c *Client) GetMyListingForApp(ctx context.Context, appBlockID, slug string) (*ListingRef, error) {
	in := map[string]string{}
	if appBlockID != "" {
		in["appBlockId"] = appBlockID
	}
	if slug != "" {
		in["slug"] = slug
	}
	if len(in) == 0 {
		return nil, fmt.Errorf("getMyListingForApp needs an appBlockId or a slug")
	}
	var out ListingRef
	if err := c.trpcQuery(ctx, trpcGetMyListingForApp, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetMyListingForEdit reads the effective listing media (icon/cover/screenshots)
// for the given AppListing id. 🔴 Side effect: for an APPROVED parent the server
// idempotently opens a shadow revision and returns ITS assets. Commands that are
// about to change the listing use this; a read-only report uses
// GetMyListingForStatus.
func (c *Client) GetMyListingForEdit(ctx context.Context, listingID string) (*ListingEditView, error) {
	var out ListingEditView
	if err := c.trpcQuery(ctx, trpcGetMyListingForEdit, map[string]any{"listingId": listingID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetMyListingForStatus is the same read with `readOnly: true`: for an APPROVED
// parent the server reports an existing shadow revision (shadowId) but never opens
// one, and with no shadow it returns the live listing with shadowId null. A server
// that predates the flag ignores the unknown key and behaves as GetMyListingForEdit.
func (c *Client) GetMyListingForStatus(ctx context.Context, listingID string) (*ListingEditView, error) {
	var out ListingEditView
	in := map[string]any{"listingId": listingID, "readOnly": true}
	if err := c.trpcQuery(ctx, trpcGetMyListingForEdit, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetAssetScanStatuses polls the scan state of the given image ids.
func (c *Client) GetAssetScanStatuses(ctx context.Context, imageIDs []int) ([]ScanStatus, error) {
	var out struct {
		Statuses []ScanStatus `json:"statuses"`
	}
	if err := c.trpcQuery(ctx, trpcGetAssetScanStatuses, map[string]any{"imageIds": imageIDs}, &out); err != nil {
		return nil, err
	}
	return out.Statuses, nil
}

// IngestAssetFromDataURI ingests inline icon bytes as a `data:image/...;base64,…`
// URI (the icon-only lean path) and returns the scannable Image id. The server
// caps the decoded size at ~2 MiB and rasterizes to PNG. `kind` is fixed to
// "icon" — the proc's schema only accepts icons on this path.
func (c *Client) IngestAssetFromDataURI(ctx context.Context, data []byte, mimeType string) (int, error) {
	dataURI := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
	// The proc returns `{ imageId: number }` (listing-meta.service.ts) — an OBJECT,
	// not a bare number.
	var out struct {
		ImageID int `json:"imageId"`
	}
	if err := c.trpcMutation(ctx, trpcIngestAssetFromDataURI, map[string]any{"dataUri": dataURI, "kind": "icon"}, &out); err != nil {
		return 0, err
	}
	return out.ImageID, nil
}

// MintImageUpload mints a presigned PUT URL for a full-resolution asset upload.
func (c *Client) MintImageUpload(ctx context.Context) (id, uploadURL string, err error) {
	build := func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+imageUploadRoute.path, nil)
	}
	status, raw, err := c.authedDo(ctx, build)
	if err != nil {
		return "", "", err
	}
	if status != http.StatusOK {
		return "", "", listingError(status, raw, imageUploadRoute)
	}
	var out struct {
		ID        string `json:"id"`
		UploadURL string `json:"uploadURL"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" || out.UploadURL == "" {
		return "", "", redact.CredentialBodyError("unexpected image-upload response", raw, err)
	}
	return out.ID, out.UploadURL, nil
}

// putPresigned uploads bytes to a presigned PUT URL. The URL is signed for a bare
// PUT (host only — Content-Type is NOT signed), so, mirroring the web client's
// `xhr.open('PUT'); xhr.send(file)`, no Content-Type / Authorization header is
// set (they would either be ignored or break the signature).
func (c *Client) putPresigned(ctx context.Context, uploadURL string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("uploading image bytes: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := c.readBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("image upload PUT failed (HTTP %d): %s", resp.StatusCode, storageErrorMessage(raw))
	}
	return nil
}

// storageErrorMessage is what a failed presigned PUT may say about the object
// store's error body: its S3-style <Code> and <Message>, each only when
// redact.ServerText accepts it, and otherwise only the body's size.
//
// 🔴 NEVER THE BODY. A SignatureDoesNotMatch body echoes the signing material
// back (<AWSAccessKeyId>, <StringToSign>, <CanonicalRequest>), and any body is
// unbounded and may hold terminal control bytes. The code is kept because it is
// the diagnosis (an expired URL, a skewed clock).
func storageErrorMessage(raw []byte) string {
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(raw, &e) == nil {
		if code, ok := redact.ServerText(e.Code); ok {
			if msg, ok := redact.ServerText(e.Message); ok {
				return code + ": " + msg
			}
			return code
		}
	}
	return redact.WithheldBody(raw)
}

// IngestAssetFullRes mints an upload URL, PUTs the raw bytes, then persists the
// Image row via persistAssetImage — the full-resolution path for cover /
// screenshot (the data-URI path is icon-only). Returns the scannable Image id.
func (c *Client) IngestAssetFullRes(ctx context.Context, data []byte, info ImageInfo) (int, error) {
	id, uploadURL, err := c.MintImageUpload(ctx)
	if err != nil {
		return 0, err
	}
	if err := c.putPresigned(ctx, uploadURL, data); err != nil {
		return 0, err
	}
	in := map[string]any{
		"url":       id,
		"mimeType":  info.MimeType,
		"sizeBytes": len(data),
	}
	// A cover video's dimensions are not read locally (ImageInfo.IsVideo): send none
	// rather than zeros, which the persist schema would refuse. The platform measures
	// every value it stores from the uploaded bytes either way.
	if !info.IsVideo() {
		in["width"] = info.Width
		in["height"] = info.Height
	}
	// persistListingAssetImage returns `{ imageId: number }` (offsite-listing.service.ts)
	// — an OBJECT, not a bare number.
	var out struct {
		ImageID int `json:"imageId"`
	}
	if err := c.trpcMutation(ctx, trpcPersistAssetImage, in, &out); err != nil {
		return 0, err
	}
	return out.ImageID, nil
}

// SetIcon attaches an ingested (icon) image to the listing.
func (c *Client) SetIcon(ctx context.Context, listingID string, imageID int) (*AttachResult, error) {
	var out AttachResult
	if err := c.trpcMutation(ctx, trpcSetIcon, map[string]any{"listingId": listingID, "imageId": imageID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetCover attaches an ingested (cover) image to the listing.
func (c *Client) SetCover(ctx context.Context, listingID string, imageID int) (*AttachResult, error) {
	var out AttachResult
	if err := c.trpcMutation(ctx, trpcSetCover, map[string]any{"listingId": listingID, "imageId": imageID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetRedMedia sets (imageID non-nil) or clears (nil) the listing's
// civitai.red-only override in `slot` ("icon" or "cover"). The same owner and
// live-listing revision rules as SetIcon / SetCover apply server-side; clearing
// sends an explicit JSON null, which is how the server tells "clear" from a
// missing field.
func (c *Client) SetRedMedia(ctx context.Context, listingID, slot string, imageID *int) (*AttachResult, error) {
	var out AttachResult
	in := map[string]any{"listingId": listingID, "slot": slot, "imageId": nil}
	if imageID != nil {
		in["imageId"] = *imageID
	}
	if err := c.trpcMutation(ctx, trpcSetRedMedia, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AddScreenshot appends an ingested screenshot (with an optional caption).
func (c *Client) AddScreenshot(ctx context.Context, listingID string, imageID int, caption string) (*AttachResult, error) {
	in := map[string]any{"listingId": listingID, "imageId": imageID}
	if caption != "" {
		in["caption"] = caption
	}
	var out AttachResult
	if err := c.trpcMutation(ctx, trpcAddScreenshot, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveScreenshot removes a screenshot by its id.
func (c *Client) RemoveScreenshot(ctx context.Context, screenshotID string) error {
	return c.trpcMutation(ctx, trpcRemoveScreenshot, map[string]any{"screenshotId": screenshotID}, nil)
}

// ReorderScreenshots writes the listing's screenshots into the given order
// (orderedIds MUST be exactly the current set).
func (c *Client) ReorderScreenshots(ctx context.Context, listingID string, orderedIDs []string) error {
	return c.trpcMutation(ctx, trpcReorderScreenshots, map[string]any{"listingId": listingID, "orderedIds": orderedIDs}, nil)
}

// BeginListingRevision opens (or reuses) a shadow-draft revision of an approved
// listing, returning the shadow id to attach media against.
func (c *Client) BeginListingRevision(ctx context.Context, listingID string) (shadowID string, created bool, err error) {
	var out struct {
		ShadowID string `json:"shadowId"`
		Created  bool   `json:"created"`
	}
	if err := c.trpcMutation(ctx, trpcBeginListingRevision, map[string]string{"listingId": listingID}, &out); err != nil {
		return "", false, err
	}
	return out.ShadowID, out.Created, nil
}

// SubmitListingRevision submits a prepared shadow revision for moderator review.
func (c *Client) SubmitListingRevision(ctx context.Context, shadowID, changelog string) (*SubmitRevisionResult, error) {
	in := map[string]any{"shadowId": shadowID}
	if changelog != "" {
		in["changelog"] = changelog
	}
	var out SubmitRevisionResult
	if err := c.trpcMutation(ctx, trpcSubmitListingRevision, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// trpcName renders a proc path as its bare proc name for error messages.
func trpcName(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}
	return path
}

// listingOp is WHAT THE CALLER ASKED THIS ROUTE FOR — a lookup, a write to the
// listing, or the ingest of an image that is attached to nothing yet. A 400 is
// worded from it, so getting it wrong makes the CLI state something false about
// the user's data.
//
// 🔴 The rule is the CALLER'S REQUEST, deliberately not "every write the server
// performs", and `getMyListingForEdit` is the entry that makes the difference
// visible: it is classified `read` because the user asked to look, while the
// server documents a side effect — for an APPROVED parent it idempotently opens
// a shadow revision (see GetMyListingForEdit). Classifying it `change` would
// tell someone whose `listingId` was rejected to go fix a value they never sent.
//
// 🔴 THE 400 ARM IS MEASURED, AND `listingOpRead`'s WORDING SURVIVES IT.
// civitai/cli#389 doubted exactly one thing: this CLI cannot see the database,
// so "nothing was changed" on a 400 was a claim about the REQUEST. The question
// it named was whether the server opens the revision BEFORE or AFTER validating
// the input. It is AFTER: the open is the LAST thing the resolver does before
// reading, and every refusal it can raise precedes it. Read in
// `civitai/civitai` at 3ff050f2568504aa0c4c302f53818baaa35fbe11,
// `src/server/services/blocks/offsite-listing.service.ts`, in source order:
//
//	:1494  loadOwnedEditableListing  → NOT_FOUND / NOT_OWNED
//	:1496  listing.revisionOfId != null → INVALID_REVISION
//	:1502  the status switch → removed FORBIDDEN, rejected MUST_RESUBMIT,
//	       anything not draft/pending/approved INVALID_REVISION
//	:1540  if (listing.status === 'approved') { beginListingRevision(...) }
//
// Every refusal the resolver can raise sits ABOVE :1540, so each one returns
// before the INSERT is attempted. The proc's zod input (`listingId` 1..64, in
// `src/server/schema/blocks/offsite-listing.schema.ts:247`) and the
// `appDeveloperProcedure` middleware both reject before the resolver is entered
// at all. `mapOffsiteError` (`src/server/routers/app-listings.router.ts:252`)
// sends NOT_FOUND→404, NOT_OWNED/FORBIDDEN→403, and every other typed code —
// INVALID_REVISION, MUST_RESUBMIT — to 400; an untyped failure becomes a 500
// with a generic message. AFTER the shadow-open only 404 (loadListingEditView's
// NOT_FOUND) and 500 are reachable. The single 400 that can fire once the
// INSERT has been ATTEMPTED is `beginListingRevision`'s `if (!winner)`
// INVALID_REVISION (:1143), and it fires only when no shadow row exists for the
// parent — i.e. precisely when nothing was written.
//
// So a 400 from this route means nothing was changed, and this classification
// is correct rather than merely convenient.
//
// 🔴 THAT SETTLES THE ERROR ARM ONLY — THE WRITE ON SUCCESS STANDS, AND GOT
// BIGGER. A SUCCESSFUL call against an APPROVED parent still mints a shadow
// revision. Since civitai/cli#453 (#422 outcome 1) `app listing` also reaches
// OFFSITE apps by slug, and every offsite app measured on civitai.com is
// approved — so minting a shadow is now the NORMAL outcome there, not an edge
// case. `app listing status` is still not a
// pure read and still must not be polled; the warnings in its `Long` and in
// README.md say so and stay. Nothing here licenses re-labelling this route, and
// nothing here makes it safe to point a live-app probe at it.
//
// 🔴 IT IS NOT THE HTTP VERB, and civitai/cli#374 is what that cost: keying it
// on the verb at the three call sites (trpcQuery → read, trpcMutation → change,
// MintImageUpload → upload) put both ingest routes on the wrong side.
// `ingestAssetFromDataUri` and `persistAssetImage` are POSTs that create an
// Image row and touch NO listing, yet reported "the server rejected this
// store-listing change … `civitai app listing status` shows the listing as it
// stands" — and in `IngestAssetFullRes` ONE user action told two stories, "no
// listing was changed" if the mint 400s and "fix the value" if the persist
// 400s, three lines later. (Both quotes are the wording OF THAT DAY; the change
// arm no longer says "fix the value" at all — see civitai/cli#391 at the arm
// itself. They are kept verbatim because they are what the bug printed.)
//
// The mirror is the dangerous direction: setIcon / setCover / addScreenshot may
// have PARTIALLY APPLIED when they 400, so wording one as a lookup asserts
// "nothing was changed" about a change that might have happened.
type listingOp int

const (
	// listingOpUnclassified is the ZERO value, and it is deliberately NOT
	// `read`: `listingRoute{path: "…"}` with the op left off is a keyed literal
	// Go accepts happily, and if the zero meant "read" that route would ship
	// silently telling users "nothing was changed" — #374's dangerous direction,
	// regenerated. Its 400 arm claims nothing instead.
	listingOpUnclassified listingOp = iota
	// listingOpRead looks something up and writes nothing.
	listingOpRead
	// listingOpChange writes the listing (or its shadow revision).
	listingOpChange
	// listingOpIngest creates or uploads an Image row that is attached to
	// nothing yet — the presigned mint, the data-URI ingest, the persist.
	listingOpIngest
)

// listingRoute is a listing-media route: its path AND what it does, in one
// value. They travel together so the op is stated ONCE, where the route is
// declared, instead of being re-derived at each call site. Open-coded, the
// predicate was wrong at ONE of its three sites (`trpcMutation`) — but that one
// site answered for two routes, and `MintImageUpload` was right, which is
// exactly why nobody spotted it: two of the three sites read correctly.
//
// The compiler does not force you to fill in `op` (a keyed literal may omit
// it), so what enforces classification is three guards that must AGREE:
// listing_op_test.go's ledger (no declared route without a behavioural case),
// its per-case hand-written `wantOp`, and procname_leak_test.go's spelled-out
// wording table — the last deliberately in another file, because editing the
// first two together is a two-line re-label that used to go green.
type listingRoute struct {
	path string
	op   listingOp
}

// name renders the route as its bare proc name for error messages.
func (r listingRoute) name() string { return trpcName(r.path) }

// ListingScopeError is a listing-media 403 whose cause is the CREDENTIAL'S SCOPE:
// the token is accepted and lacks the Apps submit scope. It is a type, not only a
// sentence, so a caller that must word the same refusal differently — `app
// submit`'s listing gate, which runs unattended in CI where "re-run `civitai
// login`" is no use — branches on the kind rather than on this message's words.
// Error() is the interactive remedy every other listing command prints.
//
// Who passes the server's check (civitai/civitai enforceTokenScope +
// app-listings.router's listingMediaCliScope): a `civitai login` token carrying
// the Apps submit bit, or a personal API key with EXACTLY Full Access (the check
// early-returns for it). A personal key scoped below Full Access never passes,
// because the Apps submit bit is excluded from Full and cannot be granted to a
// personal key at all.
type ListingScopeError struct {
	// ServerMsg is the server's words, already filtered for display.
	ServerMsg string
}

func (e *ListingScopeError) Error() string {
	return fmt.Sprintf("listing media needs the Apps submit scope (403): %s — re-run `civitai login` (an old token may predate the scope), or use a full-scope personal API key", e.ServerMsg)
}

// listingError maps a non-200 listing-media response to an actionable CLI error.
// tRPC error bodies are {error:{json:{message,code}}}; the HTTP status carries
// the mapped code (403 scope/cohort, 404 no listing, 400 attach/scan rejection).
func listingError(status int, raw []byte, route listingRoute) (err error) {
	defer func() { err = civitai.TagStatus(status, err) }()
	var env struct {
		Error struct {
			JSON struct {
				Message string `json:"message"`
				Code    int    `json:"code"`
			} `json:"json"`
		} `json:"error"`
	}
	msg := serverMessage(raw)
	if json.Unmarshal(raw, &env) == nil && env.Error.JSON.Message != "" {
		msg = env.Error.JSON.Message
	}
	// reason is what the arms below CLASSIFY on; msg is what they SHOW.
	reason := msg
	if route == imageUploadRoute {
		// The image-upload mint's success payload is a presigned PUT URL, so its
		// body is never shown — see redact.CredentialRouteMessage. The arms still
		// classify on the server's unfiltered words (redact.ErrorMessage): a
		// message the display filter withholds must not lose its classification.
		reason = redact.ErrorMessage(raw)
		msg = redact.CredentialRouteMessage(raw)
	}
	name := route.name()
	switch status {
	case http.StatusUnauthorized:
		return unauthorizedError("")
	case http.StatusForbidden:
		if isInsufficientScopeMsg(reason) {
			return &ListingScopeError{ServerMsg: msg}
		}
		// 🔴 A MODERATOR TAKEDOWN IS NOT AN ACCESS PROBLEM, and the fallback
		// below says it is. That arm answers for every non-scope 403, so it used
		// to append "managing store listings needs Apps-author access" to a
		// refusal where the caller's Apps-author access is fine and nothing
		// about access is what failed — the wrong-subject class (#374/#391) one
		// level out, on the 403 arm instead of the 400 one. The remedy it named
		// was unreachable too: no grant, no re-login and no CLI command puts a
		// delisted listing back.
		//
		// So this arm claims nothing about the account and names the only step
		// that can work. It is deliberately NOT a new exit code: 403 is tagged
		// by the deferred TagStatus above, so this stays exit 3, which is what
		// README publishes for "a moderator removed the listing".
		if isModeratorTakedownMsg(reason) {
			return fmt.Errorf("this listing is under a moderator takedown (403): %s — your account's access is not the problem and no CLI command reverses this; ask a Civitai moderator to relist it", msg)
		}
		// 🔴 THE THIRD INSTANCE OF THE WRONG-SUBJECT CLASS (#374/#391 on the 400
		// arm, #509 on the takedown arm above, this one on ownership). An
		// OWNERSHIP refusal is not an access refusal: the caller's Apps-author
		// access can be perfect — they can be a moderator, and the account that
		// submitted the publish request — and still be refused, because the gate
		// resolves ownership KIND-AWARE (onsite: the OAuth client's owner,
		// falling back to the listing's `user_id`; OFFSITE: the listing's
		// `user_id`) and has no moderator bypass. See isNotOwnedMsg for the
		// measurement and for why the offsite branch is the one that matters
		// here.
		//
		// It must sit BELOW the takedown branch. A listing can be BOTH
		// moderator-removed and owned by someone else, and the server's ownership
		// check runs FIRST, so the client only ever sees one of the two messages
		// — but if that ever changes, "ask a moderator to relist it" is the more
		// actionable of the two and should keep winning.
		// 🔴 THE REMEDY NAMES THE COLLABORATOR CASE, because the gate is
		// `resolveListingRole(...) === null` — neither owner NOR accepted
		// collaborator. An invited developer who has not accepted the seat is
		// refused here, and for them "sign in as the owner" is the wrong step
		// while "accept the invite" is the one that works. Omitting it would be
		// this arm's own defect one notch smaller.
		//
		// ⚠ KNOWN IMPRECISION, accepted: the server reports NOT_OWNED (not
		// NOT_FOUND) for a listing DELETED between its two reads — a race its
		// own source records at `offsite-listing.service.ts:2453-2460`. This
		// sentence is then confidently wrong about a listing that no longer
		// exists. It is not a regression — the catch-all it replaces was equally
		// false there — but do not tighten the wording without re-reading that.
		if isNotOwnedMsg(reason) {
			return fmt.Errorf("this listing belongs to another account (403): %s — your account's access is not the problem, and being a moderator does not help: sign in as the app's owner (`civitai whoami` shows who you are), accept a pending collaborator invite if you were sent one, or ask the owner to make the change", msg)
		}
		return fmt.Errorf("not permitted for your account (403): %s — managing store listings needs Apps-author access (invite-only beta)", msg)
	case http.StatusNotFound:
		return fmt.Errorf("no store listing found for this app (404): %s — a store listing is created when you run `civitai app submit` and is settable while the app is pending review; submit the app first, then these commands will work", msg)
	case http.StatusBadRequest:
		// 🔴 NOT `name` here. A 400 is the user's input being refused, and
		// leading with the tRPC method ("appListings.setIcon rejected the
		// request") reads as "the CLI is calling something that does not
		// exist" — the tool looks broken instead of the input (civitai/cli#363).
		// The default: arm below keeps the method name, which is where a
		// genuinely unexpected status makes it worth reporting.
		//
		// The ONE 400 that is not about the request: setRedMedia refusing because
		// the override slots do not exist on this environment yet. It must not
		// reach the change arm below ("may have partially applied" is false — the
		// server refuses before writing) nor the caller's image advice.
		if route == trpcSetRedMedia && isRedSlotsUnavailableMsg(reason) {
			return fmt.Errorf("%w (400: %s)", ErrRedSlotsUnavailable, msg)
		}
		// The SUBJECT comes from the ROUTE's op, not from the status and not
		// from the HTTP verb: naming the operation keeps the error identifiable
		// without the proc name, and a read or an image ingest must not be
		// reported as a change that did not happen.
		switch route.op {
		case listingOpRead:
			// 🔴 IT NO LONGER SAYS "check the app you named", and adding the
			// FOURTH read (appListings.listMine, the `app doctor` read) is why.
			// That route takes NO INPUT AT ALL — no slug, no listing id, no
			// image id — so the old remedy presumed a value its caller had never
			// supplied. That is civitai/cli#391's wrong-subject class exactly,
			// regenerated on the read arm instead of the change arm: one arm
			// answering for N routes may only claim what is true of all N.
			//
			// The replacement keeps the diagnostic value without the
			// presumption, because the command it names PRINTS the valid app
			// names — so a caller who did mis-name an app still gets the list
			// they needed. It also corrects the pointer: `civitai app status`
			// reads the SUBMISSIONS route, which is scoped to what the caller
			// submitted, so it cannot list a listing acquired by ownership
			// transfer or held on a collaborator seat. `app doctor` reads
			// listMine, which is scoped by ownership ∪ accepted seats.
			return fmt.Errorf("the server rejected this store-listing lookup (400): %s — nothing was changed; `civitai app doctor` lists every app you can work on", msg)
		case listingOpIngest:
			return fmt.Errorf("the server rejected the image-upload request (400): %s — no listing was changed; check the image and retry", msg)
		case listingOpChange:
			// 🔴 IT DOES NOT SAY "fix the value and retry", and civitai/cli#391
			// is why. That remedy presumes the request carried something the
			// author supplied, and this ONE arm answers for all seven change
			// routes. Re-derived per route against the call sites: five do carry
			// such a value (setIcon/setCover from the file argument,
			// addScreenshot also from --caption, removeScreenshot from the
			// screenshot id typed as argv, reorderScreenshots from the id list
			// typed as argv). `beginListingRevision` sends ONLY `listingId` —
			// minted by the CLI from a lookup that already returned 200 (the
			// live branch of runSetMedia), never typed — and
			// `submitListingRevision`'s `changelog` is CLI-minted whenever the
			// author passed --yes rather than --changelog. So the remedy was
			// false for one route and unproven for a second: the wrong-subject
			// class #374 exists to remove.
			//
			// What replaces it is true of EVERY change route, and is the whole
			// reason this arm is not the read or the ingest arm: the write may
			// have landed IN PART before the refusal. That was previously only
			// implied, by the absence of "nothing was changed". The next command
			// is unchanged — `app listing status` is still the only way to see
			// what is attached now.
			//
			// 🔴 And this arm is ALL that three of the seven get, which is why
			// it may not promise more. Concrete follow-on advice comes from
			// `attachRejectionAdvice`, reached from exactly three flows —
			// set-icon, set-cover, add-screenshot (app_listing.go's ingest and
			// attach steps) — and it names the FILE: bytes, pixel dimensions,
			// MIME. It never names a `--caption`. `rm-screenshot` and `reorder`
			// return this error bare, as do both revision steps. Measured
			// through the real command tree: set-icon renders 7 lines,
			// rm-screenshot and reorder render 1. So "the routes with a value
			// get advice elsewhere" is true of three routes, not of the five
			// that carry an author-controlled field — do not restate it as the
			// latter, which an earlier draft of this comment and of README's
			// Troubleshooting row both did.
			return fmt.Errorf("the server rejected this store-listing change (400): %s — the change may have partially applied; `civitai app listing status` shows the listing as it stands", msg)
		default:
			// An UNCLASSIFIED route. Every other arm asserts something about
			// the user's listing; none of them is safe to guess, so this one
			// says only what happened, names the call, and asks for the report
			// that is the actual next step — a route nobody classified is a CLI
			// bug, not bad user input, which is also why the proc name is a
			// deliberate exception to the #363 rule above.
			return fmt.Errorf("%s rejected the request (HTTP 400): %s — this is a CLI bug (the route is unclassified); please report it at https://github.com/civitai/cli/issues", name, msg)
		}
	case http.StatusTooManyRequests:
		return fmt.Errorf("rate limited, try again shortly (429): %s", msg)
	case http.StatusServiceUnavailable:
		return fmt.Errorf("apps unavailable (503): %s", msg)
	default:
		return fmt.Errorf("%s failed (HTTP %d): %s", name, status, msg)
	}
}
