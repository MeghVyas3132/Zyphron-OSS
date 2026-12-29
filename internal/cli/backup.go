package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/backup"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func newBackupCmd() *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{Use: "backup", Short: "Encrypted off-server backups with restic"}
	cmd.PersistentFlags().StringVar(&cfgPath, "config", backup.DefaultConfigPath, "backup settings file")

	with := func(fn func(cmd *cobra.Command, d *runtime.Docker, c backup.Config, args []string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			c, err := backup.LoadConfig(cfgPath)
			if errors.Is(err, fs.ErrNotExist) && !cmd.Flags().Changed("config") {
				if m, err2 := backup.LoadConfig(backup.ManagedConfigPath); !errors.Is(err2, fs.ErrNotExist) {
					c, err = m, err2 // set up from the dashboard
				}
			}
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
			return fn(cmd, d, c, args)
		}
	}
	restore := &cobra.Command{Use: "restore <database>", Short: "Restore a database into a new one, next to the live one",
		Long: `Restore a database ("zyphron", or a name under sources.databases) from its
latest snapshot into a new database in the same Postgres. The live database is
never touched: check the restored one, then switch over (docs/INSTALL.md,
"Restoring"). A database that already has tables is refused. One that is no
longer in the settings, or was backed up on another server, is restored into the
Postgres of the same name that runs here, or the one given with --container.`,
		Args: cobra.ExactArgs(1)}
	var r backup.Restore
	restore.Flags().StringVar(&r.Snapshot, "snapshot", "", "snapshot id (default: the latest; see zyphron backup list)")
	restore.Flags().StringVar(&r.Into, "into", "", "database to create, or an existing empty one (default: <db>_restored_<time>)")
	restore.Flags().StringVar(&r.Container, "container", "", "Postgres container to restore into (default: the one it was backed up from)")
	restore.Flags().StringVar(&r.User, "user", "", "its superuser (default: the one the backup was made as)")
	restore.RunE = with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config, args []string) error {
		r.Name = args[0]
		into, err := backup.RestoreDatabase(cmd.Context(), d, c.Target, c.Sources, r)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "restored into database %s; the live database was not changed\n", into)
		return err
	})
	var filesSnapshot string
	files := &cobra.Command{Use: "restore-files <directory>", Short: "Restore the backed-up files and volumes into a new directory",
		Args: cobra.ExactArgs(1),
		RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config, args []string) error {
			if err := backup.RestoreFiles(cmd.Context(), d, c.Target, filesSnapshot, args[0]); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "restored under %s: src/ holds host paths, volumes/ named volumes\n", args[0])
			return err
		})}
	files.Flags().StringVar(&filesSnapshot, "snapshot", "", "snapshot id (default: the latest)")
	cmd.AddCommand(
		restore, files,
		&cobra.Command{Use: "list", Short: "List the snapshots", Args: cobra.NoArgs,
			RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config, _ []string) error {
				snaps, err := backup.Snapshots(cmd.Context(), d, c.Target)
				if err != nil {
					return err
				}
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(tw, "SNAPSHOT\tTIME\tSOURCE")
				for _, s := range snaps {
					_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", s.Short, s.Time, strings.Join(s.Tags, ","))
				}
				return tw.Flush()
			})},
		&cobra.Command{Use: "init", Short: "Create the restic repository (safe to repeat)", Args: cobra.NoArgs,
			RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config, _ []string) error {
				if err := backup.Init(cmd.Context(), d, c.Target); err != nil {
					return err
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "repository ready")
				return err
			})},
		&cobra.Command{Use: "run", Short: "Back up every source now and apply the retention", Args: cobra.NoArgs,
			RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config, _ []string) error {
				id, err := backup.RunAll(cmd.Context(), d, c)
				if id != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "snapshot %s\n", id)
				}
				return err
			})},
		&cobra.Command{Use: "test", Short: "Restore the latest backup into a throwaway database and check it", Args: cobra.NoArgs,
			RunE: with(func(cmd *cobra.Command, d *runtime.Docker, c backup.Config, _ []string) error {
				if err := backup.RestoreTest(cmd.Context(), d, c.Target, c.Sources.Databases); err != nil {
					return err
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "restore test passed")
				return err
			})},
	)
	return cmd
}
