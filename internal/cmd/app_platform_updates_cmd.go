package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/civitai/cli/internal/appapi"
	"github.com/civitai/cli/internal/auth"
	"github.com/civitai/cli/internal/config"
	"github.com/civitai/cli/internal/manifest"
	"github.com/civitai/cli/pkg/civitai"
)

// newAppPlatformUpdatesCmd is `civitai app platform-updates [dir]`: apply the
// app's pending staff platform updates without submitting — what `app submit`
// and `app pull` do first — with a --json report an agent can act on.
func newAppPlatformUpdatesCmd() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "platform-updates [dir]",
		Short: "Apply pending platform updates from Civitai staff to your app",
		Long: `Apply the app's pending platform updates from Civitai staff to the app in
[dir] (default: the current directory), exactly as ` + "`civitai app submit`" + ` and
` + "`civitai app pull`" + ` do before anything else, without submitting.

A checkout of the app's source repository gets a git merge of each update's
recorded commit. Anything else — your own repository with its own history (an
app whose source is on GitHub), a directory that is not a git checkout, a tree
with uncommitted changes — gets the update applied to the working tree with a
3-way merge per file: your own edits to the same files are kept. In a git
checkout the files the update wrote are committed on their own, unless you
have uncommitted changes to one of them; once a commit holds the update,
Civitai is told it was merged. A CRLF working copy stays CRLF. A pnpm-lock.yaml
that cannot be merged is left alone and the command asks for ` + "`pnpm install`" + `;
it counts as applied once it resolves the update's versions.

On a conflict nothing of that update is written, and the command exits non-zero
naming the update, its reason and sender, each conflicting file with the hunk,
and the update's own change to the file. Edit the file to carry that change and
run the command (or ` + "`civitai app submit`" + `) again: a file that already holds the
update's change is left alone.

--json prints one JSON document on stdout: {slug, status ("ok" | "conflict" |
"error"), applied, alreadyApplied, conflicts[{id, reason, by, commitSha,
files[{path, kind, hunks, updateDiff}], resolve}]}. The human report goes to
stderr.`,
		Example: `  civitai app platform-updates
  civitai app platform-updates ./my-app --json`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			// With --json every failure is a JSON document too, so an agent never
			// has to parse a bare error line.
			fail := func(slug string, err error) error {
				if jsonOut {
					rep := newPlatformUpdateReport(slug)
					rep.Status, rep.Error = "error", puText(err.Error())
					_ = writePlatformUpdateReport(cmd, rep)
				}
				return err
			}
			m, err := manifest.Load(dir)
			if err != nil {
				return fail("", err)
			}
			cfg, err := config.Load()
			if err != nil {
				return fail(m.BlockID, err)
			}
			if cfg.Token() == "" {
				return fail(m.BlockID, civitai.Tag(civitai.ErrUnauthorized, fmt.Errorf("no token configured — run `civitai login` (or set CIVITAI_TOKEN)")))
			}
			client := appapi.NewWithSource(cfg.BaseURL(), auth.New(cfg), "")
			return runAppPlatformUpdates(cmd, client, client.GetForgejoCloneInfo, dir, m.BlockID, jsonOut)
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print the outcome as one JSON document on stdout (the human report goes to stderr)")
	return cmd
}

func runAppPlatformUpdates(cmd *cobra.Command, api platformUpdateAPI, cloneInfo cloneInfoFetcher, dir, slug string, jsonOut bool) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	human := cmd.OutOrStdout()
	if jsonOut {
		human = cmd.ErrOrStderr()
	}
	rep := newPlatformUpdateReport(slug)
	updates, err := listPendingPlatformUpdates(ctx, api, slug)
	if err == nil && len(updates) == 0 && !jsonOut {
		fmt.Fprintf(human, "No pending platform updates for %s.\n", slug)
	}
	if err == nil && len(updates) > 0 {
		source := func(ctx context.Context) (string, error) {
			info, err := cloneInfo(ctx, slug)
			if err != nil {
				return "", err
			}
			return info.SourceHTTPURL, nil
		}
		_, err = mergePlatformUpdatesWith(ctx, api, human, dir, slug, source, updates, puOpts{report: rep})
	}
	if jsonOut {
		var conflict *PlatformUpdateConflictError
		switch {
		case err == nil:
			rep.Status = "ok"
		case errors.As(err, &conflict):
			rep.Status = "conflict"
		default:
			rep.Status = "error"
			rep.Error = puText(err.Error())
		}
		if eerr := writePlatformUpdateReport(cmd, rep); eerr != nil && err == nil {
			return eerr
		}
	}
	return err
}

func newPlatformUpdateReport(slug string) *PlatformUpdateReport {
	return &PlatformUpdateReport{Slug: slug, Applied: []PlatformUpdateApplied{}, AlreadyApplied: []string{}, Conflicts: []PlatformUpdateConflict{}}
}

// writePlatformUpdateReport prints rep as one JSON document on stdout; every
// list is [], never null.
func writePlatformUpdateReport(cmd *cobra.Command, rep *PlatformUpdateReport) error {
	for i := range rep.Applied {
		if rep.Applied[i].Files == nil {
			rep.Applied[i].Files = []string{}
		}
	}
	for i := range rep.Conflicts {
		if rep.Conflicts[i].Files == nil {
			rep.Conflicts[i].Files = []PlatformUpdateConflictFile{}
		}
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}
