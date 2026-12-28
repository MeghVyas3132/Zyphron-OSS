// Package cli wires the zyphron command line: server, agent and client commands.
package cli

import "github.com/spf13/cobra"

// NewRoot returns the root zyphron command with all subcommands registered.
func NewRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "zyphron",
		Short:         "The smart SRE for people who don't have one",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newVersionCmd(), newServerCmd(), newAgentCmd(), newPlanCmd(), newBackupCmd(), newUpdateCmd(), newUpdateHostCmd())
	root.AddCommand(releaseCommands()...)
	root.AddCommand(runCommands()...)
	root.AddCommand(opsCommands()...)
	root.AddCommand(hostCommands()...)
	root.AddCommand(newGitHubCmd(), newDomainsCmd(), newDNSCmd(), newCloudflareCmd(), newEmailCmd(), newExplainCmd(), newMonitoringCmd(), newAppsCmd(), newBallastCmd(), newWatchCmd(), newAdoptCmd(), newAdoptedCmd(), newImportCmd())
	return root
}
