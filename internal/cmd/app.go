package cmd

import "github.com/spf13/cobra"

// newAppCmd is the `civitai app` command group for browsing + authoring Apps.
func newAppCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "app",
		Short: "Browse, author, and ship Civitai Apps",
		Long: `Browse, author, and ship Civitai Apps.

Browse the published App store with "civitai app list" (filter-based discovery),
search it by name with "civitai app search <query>", and inspect one App with
"civitai app view <slug>".

An App is a sandboxed static web app served in an iframe. The platform
owns the build and the runtime; the only mandatory file is block.manifest.json.
The typical authoring lifecycle is create -> validate -> submit.

"civitai app create" and "civitai app init" are the same scaffolder; both
default to the page-elements template (web components, no UI framework).
"--template page-money" is the React alternative.`,
		Example: `  civitai app list
  civitai app search panorama
  civitai app view my-block
  civitai app create my-block
  civitai app validate ./my-block
  civitai app submit ./my-block
  civitai app status
  civitai app doctor
  civitai app metrics my-block
  civitai app feedback my-block
  civitai app withdraw pubreq_01H
  civitai app dev-token my-block
  civitai app elements civitai-text-input`,
	}
	cmd.AddCommand(newAppListCmd())
	cmd.AddCommand(newAppSearchCmd())
	cmd.AddCommand(newAppViewCmd())
	cmd.AddCommand(newAppCreateCmd())
	cmd.AddCommand(newAppInitCmd())
	cmd.AddCommand(newAppValidateCmd())
	cmd.AddCommand(newAppSubmitCmd())
	cmd.AddCommand(newAppStatusCmd())
	cmd.AddCommand(newAppDoctorCmd())
	cmd.AddCommand(newAppMetricsCmd())
	cmd.AddCommand(newAppFeedbackCmd())
	cmd.AddCommand(newAppWithdrawCmd())
	cmd.AddCommand(newAppDevTokenCmd())
	cmd.AddCommand(newAppDevTunnelCmd())
	cmd.AddCommand(newAppPullCmd())
	cmd.AddCommand(newAppPlatformUpdatesCmd())
	cmd.AddCommand(newAppListingCmd())
	cmd.AddCommand(newAppElementsCmd())
	return cmd
}
