package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/civitai/cli/internal/appapi"
)

// THE VERSION-IN-REVIEW GUARD.
//
// The server replaces the author's OWN version still waiting for review with a
// new submit (civitai/civitai#11502): the old one is marked replaced, its draft
// store listing and media are kept, and moderators see only the new one. Before
// that, a second submit was refused ("withdraw it first"), and withdrawing a
// first version deleted its draft listing.
//
// This guard is what the CLI adds on top, and it is client-side only:
//
//   - a new submit carrying the SAME version as the one in review is refused,
//     naming the exact bump to make. Two submissions of one version cannot be
//     told apart in history or in the approval tag.
//   - otherwise the author is told the submit replaces the version in review
//     (by its publish-request id) and, on a TTY without --yes, asked to confirm.
//
// The read is GET /api/v1/blocks/submissions, which is scoped to the caller's
// own submissions, so a pending row there is the caller's own: exactly the one
// the server replaces. Another user's pending version never appears, and the
// server still refuses a submit over it.
//
// Like the version guard, a failed read WARNS and proceeds: this is an accident
// preventer, the server enforces the replace rule itself.

// ErrSameVersionInReview classifies the refusal of a submit whose version equals
// the version already waiting for review (errors.Is). Like ErrVersionRegression
// it is not tagged ErrBadRequest, so it exits 1: the project, not the
// invocation, is what is wrong.
var ErrSameVersionInReview = errors.New("submitted version is the version already waiting for review")

var semverCore = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

// nextPatchVersion returns MAJOR.MINOR.(PATCH+1), dropping any pre-release or
// build suffix; "" when version is not semver. The same rule App Assistant
// applies when it bumps a manifest (civitai packages/civitai-app-assistant).
func nextPatchVersion(version string) string {
	m := semverCore.FindStringSubmatch(strings.TrimSpace(version))
	if m == nil {
		return ""
	}
	patch, err := strconv.Atoi(m[3])
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s.%s.%d", m[1], m[2], patch+1)
}

// pendingInReview returns the caller's own submission of slug that waits for
// review, or nil. The server allows one pending submission per app.
func pendingInReview(subs []appapi.Submission, slug string) *appapi.Submission {
	for i := range subs {
		if appapi.SameSlug(subs[i].BlockID, slug) && strings.EqualFold(strings.TrimSpace(subs[i].Status), "pending") {
			return &subs[i]
		}
	}
	return nil
}

// sameVersionInReviewError is the refusal for a submit carrying the version in
// review, naming the exact bump.
func sameVersionInReviewError(slug string, pending *appapi.Submission) error {
	next := nextPatchVersion(pending.Version)
	bump := "set a higher \"version\" in block.manifest.json"
	if next != "" {
		bump = fmt.Sprintf("set \"version\" to %s in block.manifest.json", next)
	}
	return fmt.Errorf("%w: %s@%s is already waiting for review (%s); %s, then submit again — the new submit replaces the version in review",
		ErrSameVersionInReview, slug, pending.Version, pending.ID, bump)
}

// replacesLine is what the author is told before a submit that replaces their
// version in review.
func replacesLine(slug, version string, pending *appapi.Submission) string {
	return fmt.Sprintf("This submit replaces %s@%s, the version waiting for review (%s), with %s. Its store listing and media are kept.",
		slug, pending.Version, pending.ID, version)
}

// checkPendingReplace runs the guard described above. in is read only when
// asking (a TTY without --yes); out takes the prompt, warn the notes.
func checkPendingReplace(ctx context.Context, lister submissionLister, in io.Reader, out, warn io.Writer,
	slug, version string, assumeYes bool) error {
	if strings.TrimSpace(slug) == "" {
		return nil
	}
	subs, err := lister(ctx, slug)
	if err != nil {
		warnf(warn, "could not check whether a version of %s is waiting for review (%v) — submitting anyway; a new submit replaces your version in review.", slug, err)
		return nil
	}
	pending := pendingInReview(subs, slug)
	if pending == nil {
		return nil
	}
	if strings.TrimSpace(version) == strings.TrimSpace(pending.Version) {
		return sameVersionInReviewError(slug, pending)
	}
	if assumeYes || !stdinIsTTY() {
		// --yes (or an unattended run that already passed the submit
		// confirmation): say it, do not ask.
		warnf(warn, "%s", replacesLine(slug, version, pending))
		return nil
	}
	fmt.Fprintln(out, replacesLine(slug, version, pending))
	fmt.Fprint(out, "Replace the version in review? [y/N]: ")
	// readPromptLine, not a bufio.Reader: confirmSubmit may have read from the same stdin, and
	// a buffered read here could swallow input meant for a later prompt.
	switch strings.ToLower(strings.TrimSpace(readPromptLine(in))) {
	case "y", "yes":
		return nil
	default:
		return fmt.Errorf("submission cancelled; %s@%s is still waiting for review", slug, pending.Version)
	}
}

// onceLister wraps lister so every call after the first returns the first
// call's answer for the same blockID: the version guard and this guard read
// the same rows, and one submit makes one read.
func onceLister(lister submissionLister) submissionLister {
	type answer struct {
		subs []appapi.Submission
		err  error
	}
	seen := map[string]answer{}
	return func(ctx context.Context, blockID string) ([]appapi.Submission, error) {
		if a, ok := seen[blockID]; ok {
			return a.subs, a.err
		}
		subs, err := lister(ctx, blockID)
		seen[blockID] = answer{subs, err}
		return subs, err
	}
}
