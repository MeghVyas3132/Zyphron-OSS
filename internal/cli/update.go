package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/deploy/caddy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/upgrade"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
)

const installedBinary = "/usr/local/bin/zyphron"

// newUpdates follows Zyphron's versions with the settings of the install.
func newUpdates(state string, log *slog.Logger) *agent.Updates {
	u := &agent.Updates{Dir: filepath.Join(filepath.Dir(filepath.Dir(state)), "update"), Path: filepath.Join(filepath.Dir(state), "updates.json"),
		Version: version.Version, Log: log}
	set, err := upgradeSettings(defaultEnvFile, false)
	self, _ := os.Executable()
	_, noSystemd := exec.LookPath("systemd-run")
	switch {
	case err != nil:
		u.Unable = "the install's settings cannot be read: " + err.Error()
	case version.Version == "dev":
		u.Unable = "this is a development build"
	case self != installedBinary || noSystemd != nil:
		u.Unable = "Zyphron was not installed by install.sh here"
	}
	src := &upgrade.Upgrader{BaseURL: set.releaseURL}
	u.Latest = src.Latest
	u.Launch = func(ctx context.Context, b upgrade.Build) error { return upgrade.Launch(ctx, u.Dir, b) }
	u.Revive = func(ctx context.Context) error { return upgrade.Revive(ctx, u.Dir) }
	return u
}

// newServerTryCmd is how an update tries this version on a copy of the database.
func newServerTryCmd(open func(context.Context) (*db.DB, error)) *cobra.Command {
	return &cobra.Command{Use: "try", Hidden: true, Args: cobra.NoArgs, Short: "Bring the database up to this version and read it, then stop",
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer d.Close()
			box, err := secret.Load(defaultMasterKey) // the projects' settings are sealed with it
			if err == nil {
				d.UseSealer(box)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := d.Migrate(cmd.Context()); err != nil {
				return err
			}
			snap, err := d.Snapshot(cmd.Context())
			if err != nil {
				return fmt.Errorf("read the projects: %w", err)
			}
			for _, p := range snap.Projects {
				for _, s := range p.Services {
					if _, err := d.Releases(cmd.Context(), p.Name, s.Name); err != nil {
						return fmt.Errorf("read the releases of %s/%s: %w", p.Name, s.Name, err)
					}
				}
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%d projects read\n", len(snap.Projects))
			return err
		}}
}

// newUpdateHostCmd is the process that carries an update through (root).
func newUpdateHostCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "update-host", Hidden: true, Short: "Carry an update of Zyphron through (started by the agent)"}
	dir := cmd.PersistentFlags().String("dir", "/var/lib/zyphron/update", "the update's directory")
	cmd.AddCommand(&cobra.Command{Use: "start", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return upgrade.StartUnit(cmd.Context(), *dir)
	}}, &cobra.Command{Use: "run", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return updateHost(cmd.Context(), *dir)
	}}, &cobra.Command{Use: "caddy-tag", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), caddy.Tag())
		return err
	}}, newUpdateEdgeCmd(dir))
	return cmd
}

// newUpdateEdgeCmd replaces Caddy by the one this version was made with. The
// updater is the version before, which does not know it.
func newUpdateEdgeCmd(dir *string) *cobra.Command {
	var tag, system string
	cmd := &cobra.Command{Use: "edge", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, log := cmd.Context(), slog.New(slog.NewTextHandler(os.Stderr, nil))
		set, err := upgradeSettings(defaultEnvFile, false)
		if err != nil {
			return err
		}
		host := &upgrade.Systemd{AlivePath: filepath.Join(*dir, "alive.json"), Server: "http://127.0.0.1:7800", TokenFile: "/etc/zyphron/agent.token", Patience: time.Hour, Log: log} //nolint:gosec // G101: the path of a credential
		e := &upgrade.Edge{Dir: *dir, System: system, Tag: tag, Log: log, Idle: host.Idle,
			Hosts: upgrade.CaddyHosts(strings.TrimPrefix(defaultCaddyAdmin, "unix://"), "unix/"+defaultServerSocket)}
		if !set.unsigned {
			e.Verify = func(ctx context.Context, ref string) error {
				cosign, done, err := upgrade.Cosign(ctx, *dir)
				if err != nil {
					return err
				}
				defer done()
				return upgrade.VerifyImage(cosign, set.releaseURL)(ctx, ref)
			}
		}
		return e.Update(ctx)
	}}
	cmd.Flags().StringVar(&tag, "tag", caddy.Tag(), "of the image")
	cmd.Flags().StringVar(&system, "system", "/etc/zyphron/system.yaml", "the file that names the image")
	return cmd
}

func updateHost(ctx context.Context, dir string) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	set, err := upgradeSettings(defaultEnvFile, false)
	if err != nil {
		return err
	}
	rt, err := runtime.NewDocker()
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close() }()
	want, err := upgrade.Request(dir)
	if err != nil {
		return err
	}
	before, err := upgrade.ReadJournal(dir)
	if err != nil {
		return err
	}
	src := &upgrade.Upgrader{BaseURL: set.releaseURL, Binary: installedBinary, Current: version.Version, RequireSignature: !set.unsigned}
	if before.Over() && !set.unsigned { // not needed to finish one that was cut off
		src.Verify = func(ctx context.Context, b upgrade.Build, sums, bundle []byte) error {
			cosign, done, err := upgrade.Cosign(ctx, dir)
			if err != nil {
				return err
			}
			defer done()
			return upgrade.VerifyWith(cosign, set.releaseURL)(ctx, b, sums, bundle)
		}
	}
	//nolint:gosec // G101: the paths of credentials, not credentials
	u := &upgrade.Updater{Upgrader: src, Dir: dir, Patience: 5 * time.Minute, Log: log,
		Host: &upgrade.Systemd{Docker: rt, Dir: dir, AlivePath: filepath.Join(dir, "alive.json"), Server: "http://127.0.0.1:7800",
			TokenFile: "/etc/zyphron/agent.token", Password: defaultDBPassword, Hold: 20 * time.Second, Patience: time.Hour, Log: log}}
	rerr := u.Run(ctx, want)
	j, err := upgrade.ReadJournal(dir)
	if err != nil {
		return err
	}
	if !j.Over() {
		return cmp.Or(rerr, errors.New("not finished")) // systemd starts this again
	}
	if rerr != nil {
		log.Error("not updated", "version", j.Build.Version, "err", rerr)
	} else {
		log.Info("updated", "version", j.Build.Version)
	}
	// From here on a restart must not install the same build again.
	if err := upgrade.ForgetRequest(dir); err != nil {
		return err
	}
	if j.Step == upgrade.StepDone {
		cmd := exec.CommandContext(ctx, installedBinary, "update-host", "edge", "--dir", dir) //nolint:gosec // fixed arguments
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err() // told to stop: the next run goes on from here
			}
			log.Error("Caddy was not replaced", "err", err) // the agent tells the owner
		}
	}
	// Asked for while Caddy was being replaced: systemd starts this again.
	if next, err := upgrade.Request(dir); err == nil && next.Version != "" {
		return fmt.Errorf("%s was asked for meanwhile", next.Version)
	}
	return upgrade.RemoveUnit(ctx, dir)
}

func newUpdateCmd() *cobra.Command {
	root := &cobra.Command{Use: "update", Args: cobra.NoArgs, Short: "Zyphron's own version: which runs, whether a newer one is out, and how it is installed"}
	show := func(cmd *cobra.Command, st plan.UpdateStatus) error {
		w := cmd.OutOrStdout()
		_, _ = fmt.Fprintf(w, "Zyphron %s, following %s\n", st.Version, st.Channel)
		switch {
		case st.Unable != "":
			_, _ = fmt.Fprintf(w, "It does not update itself: %s.\n", st.Unable)
			return nil
		case st.Installing != "":
			_, _ = fmt.Fprintf(w, "%s is being installed (%s).\n", st.Installing, st.Step)
		case st.Available != "":
			_, _ = fmt.Fprintf(w, "%s is out: %s\n", st.Available, st.Notes)
		case !st.Checked.IsZero() && st.Trouble == "":
			_, _ = fmt.Fprintln(w, "That is the newest.")
		}
		if st.Waiting {
			_, _ = fmt.Fprintf(w, "It is installed within a minute%s.\n", map[bool]string{true: ", once this is over: " + st.Busy}[st.Busy != ""])
		}
		if st.Trouble != "" {
			_, _ = fmt.Fprintf(w, "The last look for a newer one failed: %s\n", st.Trouble)
		}
		if l := st.Last; l != nil && !l.OK {
			_, _ = fmt.Fprintf(w, "%s was not installed on %s: %s\n", l.Version, l.Ended.Local().Format(time.RFC1123Z), l.Why)
		}
		_, _ = fmt.Fprintln(w, map[string]string{
			plan.UpdateOff: "It does not look for newer ones.", plan.UpdateTell: "It tells you of newer ones and leaves installing them to you.",
			plan.UpdateWindow: "It installs newer ones in the two hours after " + st.At + " " + cmp.Or(st.Zone, "UTC") + ".",
			plan.UpdateAlways: "It installs newer ones as soon as nothing else is going on."}[st.Mode])
		return nil
	}
	sub := func(use, short, method, path string) *cobra.Command {
		c := &cobra.Command{Use: use, Args: cobra.NoArgs, Short: short}
		f := ownerFlags(c)
		c.RunE = func(cmd *cobra.Command, _ []string) error {
			var st plan.UpdateStatus
			if err := f.call(cmd.Context(), method, path, nil, &st); err != nil {
				return err
			}
			return show(cmd, st)
		}
		return c
	}
	status := sub("update", "", "GET", "/v1/update")
	root.RunE = status.RunE
	root.Flags().AddFlagSet(status.Flags())
	set := &cobra.Command{Use: "set", Args: cobra.NoArgs, Short: "Choose the channel, and whether newer versions are installed by themselves",
		Example: "  zyphron update set --mode window --at 03:30 --zone Europe/Paris\n  zyphron update set --channel main --mode always"}
	sf := ownerFlags(set)
	var p plan.UpdatePolicy
	set.Flags().StringVar(&p.Channel, "channel", "", "stable (releases), beta (release candidates too) or main (every push that passed all checks)")
	set.Flags().StringVar(&p.Mode, "mode", "", "off, tell, window (in the two hours after --at) or always")
	set.Flags().StringVar(&p.At, "at", "", "start of the window, e.g. 03:30")
	set.Flags().StringVar(&p.Zone, "zone", "", "time zone of --at, e.g. Europe/Paris (default UTC)")
	set.RunE = func(cmd *cobra.Command, _ []string) error {
		var st plan.UpdateStatus
		if err := sf.call(cmd.Context(), "GET", "/v1/update", nil, &st); err != nil {
			return err
		}
		next := st.UpdatePolicy // what is not given stays
		next.Channel, next.Mode = cmp.Or(p.Channel, next.Channel), cmp.Or(p.Mode, next.Mode)
		next.At, next.Zone = cmp.Or(p.At, next.At), cmp.Or(p.Zone, next.Zone)
		if err := sf.call(cmd.Context(), "PUT", "/v1/update", next, &st); err != nil {
			return err
		}
		return show(cmd, st)
	}
	root.AddCommand(set, sub("check", "Look for a newer version now", "GET", "/v1/update?check=true"),
		sub("install", "Install the newest version now", "POST", "/v1/update"),
		sub("cancel", "Do not install it after all, while it still waits", "DELETE", "/v1/update"))
	return root
}
