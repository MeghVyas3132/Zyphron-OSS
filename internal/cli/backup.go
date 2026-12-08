package cli

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/backup"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func newBackupCmd() *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{Use: "backup", Short: "Encrypted off-server backups with restic"}
	cmd.PersistentFlags().StringVar(&cfgPath, "config", backup.DefaultConfigPath, "backup settings file")

	with := func(fn func(cmd *cobra.Command, d *runtime.Docker, c backup.Config) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, _ []string) error {
			c, err := backup.LoadConfig(cfgPath)
			if err != nil {
				return err
			}
			d, err := runtime.NewDocker()
			if err != nil {
				return err
			}
			defer func() { _ = d.Close() }()
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			cmd.SetContext(ctx)
			return fn(cmd, d, c)
		}
	}
	cmd.AddCommand(
		&cobra.Command{Use: "init", Short: "Create the restic repository (safe to repeat)", Args: cobra.NoArgs,
			RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config) error {
				if err := backup.Init(cmd.Context(), d, c.Target); err != nil {
					return err
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "repository ready")
				return err
			})},
		&cobra.Command{Use: "run", Short: "Back up the database and paths now", Args: cobra.NoArgs,
			RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config) error {
				id, err := backup.Run(cmd.Context(), d, c.Target, c.Sources)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "snapshot %s\n", id)
				return err
			})},
		&cobra.Command{Use: "test", Short: "Restore the latest backup into a throwaway database and check it", Args: cobra.NoArgs,
			RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config) error {
				if err := backup.RestoreTest(cmd.Context(), d, c.Target, c.Sources.Databases); err != nil {
					return err
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "restore test passed")
				return err
			})},
	)
	return cmd
}
