package cli

import (
	"fmt"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
	"github.com/spf13/cobra"
)

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the zyphron version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "zyphron %s (commit %s)\n", version.Version, version.Commit)
			return err
		},
	}
}
