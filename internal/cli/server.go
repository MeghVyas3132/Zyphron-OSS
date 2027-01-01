package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/build"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/explain"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/registry"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/sealed"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/domains"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/watchdog"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/web"
)

const defaultDBPassword = "/etc/zyphron/secrets/postgres-password" //nolint:gosec // a path

// defaultServerEnvFile holds settings only the server's unit reads.
const defaultServerEnvFile = "/etc/zyphron/server.env"

// defaultDB is the bootstrap Postgres from system.yaml; the password comes from
// --db-password-file so it never appears in argv or shell history.
const defaultDB = "postgres://zyphron@127.0.0.1:5433/zyphron?sslmode=disable"

// dbURL returns raw with the password from passwordFile (if set) filled in.
func dbURL(raw, passwordFile string) (string, error) {
	if passwordFile == "" {
		return raw, nil
	}
	b, err := os.ReadFile(passwordFile)
	if err != nil {
		return "", fmt.Errorf("read db password file: %w", err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("db url: %w", err)
	}
	user := "zyphron"
	if u.User != nil && u.User.Username() != "" {
		user = u.User.Username()
	}
	u.User = url.UserPassword(user, strings.TrimSpace(string(b)))
	return u.String(), nil
}

// writeSecret creates path with mode 0600; it never overwrites an existing file.
func writeSecret(path, secret string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(secret + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func newServerCmd() *cobra.Command {
	var rawDB, dbPasswordFile, listen, domain, network string
	var allocMB, defaultMemMB int
	var registryURL string
	var mail mailSettings
	var pipe pipelineSettings
	var publicURL, keyFile, publicIP, dnsSettingsPath, dnsSecretPath, profile string
	var self compile.SelfHost
	var dashboardURL string
	var noLanding bool
	open := func(ctx context.Context) (*db.DB, error) {
		pw := dbPasswordFile
		if pw == "" && rawDB == defaultDB {
			if _, err := os.Stat(defaultDBPassword); err == nil {
				pw = defaultDBPassword // the install's own database
			}
		}
		u, err := dbURL(rawDB, pw)
		if err != nil {
			return nil, err
		}
		return db.Open(ctx, u)
	}
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the Zyphron server (dashboard, API, state, scheduler)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if profile != agent.ProfileLite && profile != agent.ProfileFull {
				return fmt.Errorf("--profile %q: want lite or full", profile)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
			lite := profile == agent.ProfileLite
			if lite {
				// No BuildKit and no registry: deploys name images; no pipelines,
				// no GitHub App, no image retention.
				log.Info("lite profile: image deploys only")
				publicURL, registryURL = "", ""
			}
			// Listen first: until the database answers, /healthz says why (503),
			// which the self-deploy keeper quotes when a new server cannot start.
			ln, err := net.Listen("tcp", listen)
			if err != nil {
				return err
			}
			boot := &bootHandler{release: os.Getenv("ZYPHRON_SELF_RELEASE")}
			srv := &http.Server{Handler: boot, ReadHeaderTimeout: 10 * time.Second}
			errc := make(chan error, 1)
			go func() { errc <- srv.Serve(ln) }()
			// Requests under way finish; long polls and streams end at once.
			drain := func() {
				shutdown, cancel := context.WithTimeout(context.Background(), 70*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutdown)
			}
			defer drain()
			log.Info("zyphron server listening", "addr", ln.Addr().String())
			d, err := retryUntil(ctx, 2*time.Second, boot, log, "open the database", func(ctx context.Context) (*db.DB, error) {
				d, err := open(ctx)
				if err != nil {
					return nil, err
				}
				if err := d.Migrate(ctx); err != nil {
					d.Close()
					return nil, err
				}
				return d, nil
			})
			if err != nil {
				return err
			}
			defer d.Close()
			var box sealed.Box // nil without a master key: settings with secrets are off
			if b, err := secret.Load(keyFile); err == nil {
				box = b
			}
			models := explain.NewStore(d, box)
			emails, kinds, err := emailStore(mail, box, d)
			if err != nil {
				return err
			}
			notifier := &notify.Notifier{Dest: emails.Dest, Kinds: kinds, Feed: d, Timeline: d.ReleaseTimeline, Log: log}
			mailed := make(chan struct{})
			go func() { defer close(mailed); notifier.Run(ctx) }()
			defer func() { // before the database closes: what was not sent is put down
				stop()
				select {
				case <-mailed:
				case <-time.After(5 * time.Second):
				}
			}()
			base, err := baseFrom(domain, cmd.Flags().Changed("domain") || os.Getenv("ZYPHRON_DOMAIN") != "", publicIP)
			if err != nil {
				return err
			}
			base.Network, base.DefaultMemoryMB, base.Self = network, defaultMemMB, self
			if err := sealEnv(ctx, d, keyFile, log); err != nil {
				return err
			}
			// Known before the first plan: the agent makes Caddy serve it.
			if dashboardURL == "" {
				dashboardURL = web.DefaultURL(base, listen)
			}
			base.Dashboard = publicHost(dashboardURL)
			if publicURL == "" && base.Dashboard != "" && !lite && !cmd.Flags().Changed("public-url") {
				if _, err := os.Stat(keyFile); err == nil {
					publicURL = "https://" + base.Dashboard
				}
			}
			gh, err := gitHubSettings(publicURL, keyFile, d, log)
			if err != nil {
				return err
			}
			runner, own, err := pipe.runner(d, gh)
			if err != nil {
				return err
			}
			// A self-deploy starts this server beside the previous one, which
			// still works on its runs until it stops.
			var interrupted []string
			selfRelease := os.Getenv("ZYPHRON_SELF_RELEASE")
			beside := false
			if selfRelease != "" {
				st, err := d.ReleaseStatus(ctx, selfRelease)
				if err != nil && !errors.Is(err, db.ErrNotFound) {
					return err
				}
				beside = st == db.StatusReleasing
			}
			if !beside {
				if interrupted, err = own.cutOff(ctx); err != nil {
					return err
				}
			}
			var ghCfg *api.GitHubConfig
			var hook *github.Webhook
			listeners := notifiers{noPreviews{notifier}}
			report := func([]string) {}
			if gh != nil {
				reporter := &github.Reporter{Apps: gh, Logs: d, Deployments: d, Feed: d, Log: log}
				defer reporter.Close()
				runner.Observer = reporter
				report = func(ids []string) { reportInterrupted(ctx, d, reporter, ids) }
				listeners = append(listeners, reporter)
				hook = &github.Webhook{Store: hookStore{DB: d, Settings: gh}, Runs: runner, Log: log}
				ghCfg = &api.GitHubConfig{PublicURL: publicURL, App: gh, Links: d, Webhook: hook}
			}
			dns := dnsConnection(base, d, keyFile, dnsconf.Paths{Settings: dnsSettingsPath, Secret: dnsSecretPath, Key: keyFile}, log)
			var runs api.Runner = runner
			if lite {
				runs = nil
			}
			handler, releaser := api.NewServer(api.Config{Done: ctx.Done(), Store: d, Model: d, Jobs: d, Runs: runs, RunStore: d, GitHub: ghCfg, Log: log,
				Base: base, Domains: d, Adopted: d, Ops: d, DNS: dns, Email: emails, Explain: models, Monitoring: api.NewMonitoringStore(d, box),
				AllocatableMB: allocatable(allocMB), Notifier: listeners,
				AfterPromotion: retention(registryURL, d, log), PreviewGone: freePreviewImages(registryURL, log)})
			runner.Releaser, runner.Preview, runner.SetDetected = releaser, releaser.Preview, d.SetDetected
			if err := releaser.Refresh(ctx); err != nil {
				log.Error("publish the plan at start", "err", err)
			}
			go releaser.KeepPublished(ctx, 5*time.Second)
			go domainPoller(base, d, listeners, releaser, log).Run(ctx)
			go (&watchdog.Watchdog{Store: d, Feed: recordOrFail(d, listeners), Log: log, Open: openKinds(d)}).Run(ctx)
			go api.RunBurn(ctx, d, recordAndNotify(d, listeners, log), log)
			go releaser.RunScaler(ctx)
			go releaser.RunRecords(ctx)
			if hook != nil {
				go hook.KeepUp(ctx, gh.App, func(ctx context.Context) ([]github.Pushed, error) {
					links, shas, err := d.LastPushes(ctx)
					out := make([]github.Pushed, len(links))
					for i, l := range links {
						out[i] = github.Pushed{Link: github.Link(l), SHA: shas[i]}
					}
					return out, err
				})
			}
			go releaser.RunLearner(ctx)
			go upkeep(ctx, d, recordAndNotify(d, listeners, log), log)
			go func() {
				if beside {
					if !previousStopped(ctx, d, selfRelease) {
						return
					}
					var err error
					if interrupted, err = own.cutOff(ctx); err != nil {
						log.Error("mark the previous server's runs", "err", err)
						return
					}
				}
				if len(interrupted) == 0 {
					return
				}
				log.Warn("runs interrupted by the last server stop", "runs", interrupted)
				report(interrupted)
				if !lite {
					runAgain(ctx, d, runner, interrupted, log)
				}
			}()
			if hook != nil {
				hook.PRs = releaser // a closed pull request's preview is removed
			}
			cfg := web.Config{DB: d, API: handler, Base: base, URL: dashboardURL, NoLanding: noLanding, Lite: lite, GitHub: gh, DNS: dns,
				Email: emails, Explain: models, AllocatableMB: allocatable(allocMB), Done: ctx.Done(), Log: log}
			// Zyphron as a service of its own answers at its project's address too.
			// Otherwise that is any app's, and must not ask for the owner's passkey.
			if os.Getenv("ZYPHRON_SELF_RELEASE") != "" && dashboardURL == "https://"+base.Domain {
				cfg.AlsoURLs = []string{"https://" + base.Host("zyphron")}
			}
			pages, err := web.New(cfg)
			if err != nil {
				return err
			}
			defer drain() // before the database closes: requests under way need it
			boot.ready(pages)
			log.Info("zyphron server ready")
			select {
			case err := <-errc:
				if errors.Is(err, http.ErrServerClosed) {
					return nil
				}
				return err
			case <-ctx.Done():
			}
			return nil
		},
	}
	defDB := os.Getenv("ZYPHRON_DB")
	if defDB == "" {
		defDB = defaultDB
	}
	cmd.PersistentFlags().StringVar(&rawDB, "db", defDB, "Postgres URL without the password (or ZYPHRON_DB)")
	cmd.PersistentFlags().StringVar(&dbPasswordFile, "db-password-file", "", "file holding the Postgres password (e.g. /etc/zyphron/secrets/postgres-password)")
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:7800", "listen address")
	cmd.Flags().StringVar(&profile, "profile", envOr("ZYPHRON_PROFILE", agent.ProfileFull), "install profile: lite (deploys images only) or full (builds too) (or ZYPHRON_PROFILE)")
	cmd.Flags().StringVar(&domain, "domain", envOr("ZYPHRON_DOMAIN", "localhost"), "base domain: projects answer at <project>.<domain> (or ZYPHRON_DOMAIN)")
	cmd.Flags().StringVar(&publicIP, "public-ip", os.Getenv("ZYPHRON_PUBLIC_IP"), "the server's public IPs, comma separated (v4,v6): custom domains may point at any; alone (no --domain), projects answer at <project>.<first ip>.sslip.io (or ZYPHRON_PUBLIC_IP)")
	cmd.PersistentFlags().StringVar(&dashboardURL, "dashboard-url", os.Getenv("ZYPHRON_DASHBOARD_URL"), "where you open the dashboard; passkeys are bound to its host (default https://<domain>, or http://localhost:<port> without one) (or ZYPHRON_DASHBOARD_URL)")
	cmd.Flags().BoolVar(&noLanding, "no-landing", os.Getenv("ZYPHRON_NO_LANDING") != "", "send / to the login page instead of showing Zyphron's landing page (or ZYPHRON_NO_LANDING=1)")
	cmd.Flags().StringVar(&dnsSettingsPath, "dns-settings", defaultDNSSettings, "DNS settings from `zyphron dns set`: with Cloudflare, its token runs the per-project proxy switch")
	cmd.Flags().StringVar(&dnsSecretPath, "dns-secret", defaultDNSSecret, "the DNS provider's secret, written by `zyphron dns set`")
	cmd.Flags().StringVar(&network, "network", envOr("ZYPHRON_NETWORK", "zyphron"), "Docker network app containers join (the one Caddy is on) (or ZYPHRON_NETWORK)")
	cmd.Flags().StringVar(&self.ConfigDir, "self-config-dir", os.Getenv("ZYPHRON_SELF_CONFIG_DIR"), "self-deploy: the host directory mounted at /etc/zyphron in Zyphron's server container (default /etc/zyphron) (or ZYPHRON_SELF_CONFIG_DIR)")
	cmd.Flags().StringVar(&self.SourcesDir, "self-sources-dir", os.Getenv("ZYPHRON_SELF_SOURCES_DIR"), "self-deploy: the host's checkout directory (default /var/lib/zyphron/sources) (or ZYPHRON_SELF_SOURCES_DIR)")
	cmd.Flags().StringVar(&self.BuildKitDir, "self-buildkit-dir", os.Getenv("ZYPHRON_SELF_BUILDKIT_DIR"), "self-deploy: the host directory of BuildKit's socket (default /run/zyphron/buildkit) (or ZYPHRON_SELF_BUILDKIT_DIR)")
	cmd.Flags().StringSliceVar(&self.Networks, "self-networks", splitEnv("ZYPHRON_SELF_NETWORKS"), "self-deploy: networks the server container joins besides --network (default zyphron-db,zyphron-build) (or ZYPHRON_SELF_NETWORKS)")
	cmd.Flags().StringVar(&self.DB, "self-db", os.Getenv("ZYPHRON_SELF_DB"), "self-deploy: the server container's Postgres URL without the password (default the zyphron-postgres container) (or ZYPHRON_SELF_DB)")
	cmd.Flags().IntVar(&defaultMemMB, "default-memory-mb", 256, "memory limit for services that set none")
	addMailFlags(cmd.Flags(), &mail)
	cmd.Flags().StringVar(&mail.events, "mail-events", os.Getenv("ZYPHRON_MAIL_EVENTS"), "comma-separated event kinds that email; x.* matches a prefix (default: promoted, rolled back, failed, incidents, domain.unrouted, resource.raised, host pressure, certificates)")
	cmd.Flags().StringVar(&registryURL, "registry", "http://127.0.0.1:5000", "the image registry builds push to; old images are deleted after each promotion (empty: no retention)")
	cmd.Flags().StringVar(&publicURL, "public-url", os.Getenv("ZYPHRON_PUBLIC_URL"), "https URL GitHub reaches this server at, for the GitHub App and webhooks (default the dashboard's; \"\" turns GitHub off) (or ZYPHRON_PUBLIC_URL)")
	cmd.Flags().StringVar(&keyFile, "master-key-file", defaultMasterKey, "key that encrypts stored credentials (written by server init)")
	cmd.Flags().StringVar(&pipe.buildkit, "buildkit", "unix:///run/zyphron/buildkit/buildkitd.sock", "BuildKit daemon that builds images")
	cmd.Flags().StringVar(&pipe.sources, "sources", "/var/lib/zyphron/sources", "where checkouts live during a run (the agent's --job-sources)")
	cmd.Flags().StringVar(&pipe.localRepos, "local-repos", "", "allow manual runs from git repositories under this directory")
	cmd.Flags().StringVar(&pipe.pushRegistry, "push-registry", "zyphron-registry:5000", "the registry as BuildKit reaches it")
	cmd.Flags().StringVar(&pipe.pullRegistry, "pull-registry", "127.0.0.1:5000", "the registry as the agent's Docker reaches it")
	cmd.Flags().IntVar(&allocMB, "allocatable-mb", -1, "memory limits the server may hand out in all; -1: host memory minus 2 GiB, 0: no admission check")

	var agentTokenFile, masterKeyFile, initProfile, baseDomain, initIP, envFile string
	var quickStart bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Create the database schema, print a new owner token and write or print an agent token",
		Long: `Create the database schema, print a new owner token and write or print an agent token.

With --profile, --base-domain, --quick-start or --public-ip it also records the
install's settings in --env-file, which the agent and server units read:
  --base-domain zyphron.example   projects answer at <project>.zyphron.example
  --quick-start --public-ip <ip>  no DNS yet: projects answer at <project>.<ip>.sslip.io`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			fl := cmd.Flags()
			if fl.Changed("profile") || fl.Changed("base-domain") || fl.Changed("quick-start") || fl.Changed("public-ip") {
				// The installer has written the profile chosen there: only --profile changes it.
				now, err := readEnvFile(envFile)
				if err != nil {
					return fmt.Errorf("read %s: %w", envFile, err)
				}
				if p := now["ZYPHRON_PROFILE"]; p != "" && !fl.Changed("profile") {
					initProfile = p
				}
				kv, err := installSettings(initProfile, baseDomain, quickStart, initIP)
				if err != nil {
					return err
				}
				if err := setEnvFile(envFile, kv); err != nil {
					return fmt.Errorf("write %s: %w", envFile, err)
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Settings written to %s (restart zyphron-agent and zyphron-server to apply them)\n", envFile); err != nil {
					return err
				}
			}
			d, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer d.Close()
			if err := d.Migrate(cmd.Context()); err != nil {
				return err
			}
			msg, err := ensureMasterKey(masterKeyFile)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), msg); err != nil {
				return err
			}
			owner, err := d.CreateToken(cmd.Context(), db.KindOwner)
			if err != nil {
				return err
			}
			agent, err := d.CreateToken(cmd.Context(), db.KindAgent)
			if err != nil {
				return err
			}
			if agentTokenFile != "" {
				if err := writeSecret(agentTokenFile, agent); err != nil {
					return fmt.Errorf("write agent token: %w", err)
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Owner token (shown once, keep it safe): %s\nAgent token written to %s\n", owner, agentTokenFile)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"Owner token (shown once, keep it safe): %s\nAgent token (put in the agent's token file): %s\n", owner, agent)
			return err
		},
	}
	initCmd.Flags().StringVar(&agentTokenFile, "agent-token-file", "", "write the agent token to this file (mode 0600) instead of printing it")
	initCmd.Flags().StringVar(&initProfile, "profile", envOr("ZYPHRON_PROFILE", agent.ProfileFull), "install profile: lite (deploys images only) or full (builds too); without it the installer's choice stays")
	initCmd.Flags().StringVar(&baseDomain, "base-domain", "", "projects answer at <project>.<base-domain> (point <base> and *.<base> at this server)")
	initCmd.Flags().BoolVar(&quickStart, "quick-start", false, "no DNS yet: projects answer at <project>.<ip>.sslip.io (needs --public-ip)")
	initCmd.Flags().StringVar(&initIP, "public-ip", "", "this server's public IP address")
	initCmd.Flags().StringVar(&envFile, "env-file", defaultEnvFile, "where the install's settings are written")
	initCmd.Flags().StringVar(&masterKeyFile, "master-key-file", defaultMasterKey,
		"key that seals stored credentials; created if missing, never replaced (back it up with the database)")
	passkeyCmd := &cobra.Command{
		Use:   "passkey",
		Short: "Print a one-time link that adds a passkey for the dashboard",
		Long: `Print a one-time link that adds a passkey for the dashboard.

This is how the owner gets in the first time, and again after losing every
passkey: the dashboard has no sign-up page. The link works once, for 15 minutes.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			u, err := dashboardFrom(dashboardURL, listen, defaultEnvFile, defaultServerEnvFile)
			if err != nil {
				return err
			}
			d, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer d.Close()
			tok, err := d.CreatePasskeyLink(cmd.Context(), 15*time.Minute)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Open this within 15 minutes, on the device whose passkey you want to use:\n\n  %s/passkey/%s\n\n", u, tok)
			return err
		},
	}
	cmd.AddCommand(newServerTryCmd(open), initCmd, newTokenCmd(open), passkeyCmd)
	return cmd
}

// dashboardFrom is where the dashboard answers: as given, or from the install's
// settings, which the server's unit reads and a command typed by hand does not.
// Later files win, as in the unit.
func dashboardFrom(given, listen string, envFiles ...string) (string, error) {
	set := map[string]string{}
	for _, f := range envFiles {
		kv, err := readEnvFile(f)
		if err != nil {
			return "", fmt.Errorf("read the install's settings: %w (try sudo)", err)
		}
		maps.Copy(set, kv)
	}
	for _, k := range []string{"ZYPHRON_DOMAIN", "ZYPHRON_PUBLIC_IP", "ZYPHRON_DASHBOARD_URL"} {
		if v := os.Getenv(k); v != "" {
			set[k] = v
		}
	}
	if given == "" {
		given = set["ZYPHRON_DASHBOARD_URL"]
	}
	if given != "" {
		return strings.TrimRight(given, "/"), nil
	}
	domain := set["ZYPHRON_DOMAIN"]
	base, err := baseFrom(cmp.Or(domain, "localhost"), domain != "", set["ZYPHRON_PUBLIC_IP"])
	if err != nil {
		return "", err
	}
	return web.DefaultURL(base, listen), nil
}

// newTokenCmd issues tokens after init: e.g. one for the outside-in watcher.
func newTokenCmd(open func(context.Context) (*db.DB, error)) *cobra.Command {
	var kind, file string
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a token: owner, agent, or watch (the outside-in watcher: heartbeats and targets only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if kind != db.KindOwner && kind != db.KindAgent && kind != db.KindWatch {
				return fmt.Errorf("--kind must be owner, agent or watch, not %q", kind)
			}
			d, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer d.Close()
			tok, err := d.CreateToken(cmd.Context(), kind)
			if err != nil {
				return err
			}
			if file != "" {
				if err := writeSecret(file, tok); err != nil {
					return fmt.Errorf("write token: %w", err)
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s token written to %s\n", kind, file)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s token (shown once): %s\n", kind, tok)
			return err
		},
	}
	create.Flags().StringVar(&kind, "kind", "", "owner, agent or watch (required)")
	create.Flags().StringVar(&file, "file", "", "write the token to this new file (mode 0600) instead of printing it")
	list := &cobra.Command{
		Use:   "list",
		Short: "List the tokens that work, the agent's and the outside monitor's too",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer d.Close()
			return listTokens(cmd.Context(), cmd.OutOrStdout(), d)
		},
	}
	revoke := &cobra.Command{
		Use:   "revoke <id>",
		Short: "Make a token of any kind useless at once (the ids: zyphron server token list)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return fmt.Errorf("token id %q: want a number (see: zyphron server token list)", args[0])
			}
			d, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer d.Close()
			return revokeToken(cmd.Context(), cmd.OutOrStdout(), d, id)
		},
	}
	cmd := &cobra.Command{Use: "token", Short: "Manage API tokens"}
	cmd.AddCommand(create, list, revoke)
	return cmd
}

type tokenStore interface {
	Tokens(ctx context.Context) ([]db.Token, error)
	RevokeTokenID(ctx context.Context, id int64) (string, error)
	Audit(ctx context.Context, actor, action string, detail any) error
}

func listTokens(ctx context.Context, w io.Writer, d tokenStore) error {
	toks, err := d.Tokens(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tKIND\tNAME\tCREATED\tLAST USED")
	for _, t := range toks {
		used := "never"
		if t.LastUsedAt != nil {
			used = t.LastUsedAt.Local().Format("2006-01-02 15:04")
		}
		_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", t.ID, t.Kind, t.Name, t.CreatedAt.Local().Format("2006-01-02 15:04"), used)
	}
	return tw.Flush()
}

func revokeToken(ctx context.Context, w io.Writer, d tokenStore, id int64) error {
	kind, err := d.RevokeTokenID(ctx, id)
	if err != nil {
		return err
	}
	if kind == "" {
		return fmt.Errorf("no token %d works (see: zyphron server token list)", id)
	}
	if err := d.Audit(ctx, "owner", "token.revoke", map[string]any{"id": id, "kind": kind}); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s token %d works no more\n", kind, id)
	if err == nil && kind != db.KindOwner {
		_, err = fmt.Fprintf(w, "If it was the one in use: zyphron server token create --kind %s, and put the new one in its place.\n", kind)
	}
	return err
}

// retention deletes images beyond each service's keep_releases (default 5) promoted releases.
func retention(registryURL string, m registry.Model, log *slog.Logger) func(context.Context) {
	if registryURL == "" {
		return nil
	}
	u, err := url.Parse(registryURL)
	if err != nil || u.Host == "" {
		log.Error("bad --registry; no image retention", "registry", registryURL)
		return nil
	}
	return func(ctx context.Context) {
		if err := registry.RetainAll(ctx, registry.Client{Base: registryURL}, m, 5); err != nil {
			log.Error("image retention", "err", err)
		}
	}
}

// openKinds is the kinds of the problems that are open now.
func openKinds(d *db.DB) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		evs, err := d.OpenProblems(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(evs))
		for _, e := range evs {
			out = append(out, e.Kind)
		}
		return out, nil
	}
}

// upkeep looks after Zyphron's own history until ctx ends: it seals what an
// older server stored in the clear, once a day it deletes what is past its time,
// and on Mondays it sends the week's report.
func upkeep(ctx context.Context, d *db.DB, feed func(context.Context, []release.Event), log *slog.Logger) {
	var pruned time.Time
	reported := ""
	rolled := time.Time{} // up to when the hours of the metrics are added up
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		now := time.Now()
		// Two days back at first and once a day, the last hours otherwise. What
		// an agent kept while the server was away is added up as it comes.
		since := now.Add(-2 * time.Hour)
		if rolled.IsZero() || now.Sub(pruned) >= 24*time.Hour {
			since = now.Add(-50 * time.Hour)
		}
		if err := d.RollMetrics(ctx, since, now); err != nil {
			if ctx.Err() == nil {
				log.Error("metrics", "err", err)
			}
		} else {
			rolled = now
		}
		if n, err := d.SealStored(ctx); err != nil {
			if ctx.Err() == nil {
				log.Error("seal what was stored in the clear", "err", err)
			}
		} else if n > 0 {
			log.Info("sealed the environment in stored plans", "rows", n)
		}
		if now.Sub(pruned) >= 24*time.Hour {
			if n, err := d.Prune(ctx, now); err != nil {
				if ctx.Err() == nil {
					log.Error("delete old history", "err", err)
				}
			} else {
				pruned = now
				if n > 0 {
					log.Info("old history deleted", "rows", n)
				}
			}
		}
		if day := now.UTC().Format(time.DateOnly); day != reported {
			e, due, err := ops.Weekly(now, func(from, to time.Time) (ops.Report, error) { return api.Report(ctx, d, from, to) })
			switch {
			case err != nil && ctx.Err() == nil:
				log.Error("weekly report", "err", err)
			case due: // stored under the week's id: a restart does not send it again
				feed(ctx, []release.Event{e})
				reported = day
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

const defaultMasterKey = "/etc/zyphron/secrets/master.key"

// ensureMasterKey creates the master key unless it exists.
func ensureMasterKey(path string) (string, error) {
	created, err := secret.Generate(path)
	if err != nil {
		return "", fmt.Errorf("master key: %w", err)
	}
	if created {
		return "Master key written to " + path + " (back it up: stored credentials cannot be read without it)", nil
	}
	return "Master key kept at " + path, nil
}

// allocatable resolves --allocatable-mb: -1 reads the host's memory.
func allocatable(flag int) int {
	if flag >= 0 {
		return flag
	}
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0 // not Linux: no admission check
	}
	return allocatableFrom(string(b), 2048)
}

// allocatableFrom is MemTotal minus reserveMB for the system and Zyphron itself.
func allocatableFrom(meminfo string, reserveMB int) int {
	return max(resources.MemInfoMB(meminfo, "MemTotal")-reserveMB, 0)
}

type mailSettings struct {
	smtpURL, resendKeyFile, from, to, events string
}

// addMailFlags adds the email settings every command shares. The SMTP URL can
// hold a password, so it comes from ZYPHRON_SMTP_URL only, never argv (ps
// shows argv to every user). Put them in /etc/zyphron/zyphron.env, which the
// server and the agent both read.
func addMailFlags(f *pflag.FlagSet, m *mailSettings) {
	m.smtpURL = os.Getenv("ZYPHRON_SMTP_URL")
	f.StringVar(&m.resendKeyFile, "resend-key-file", os.Getenv("ZYPHRON_RESEND_KEY_FILE"), "send email through Resend with the API key in this file (or ZYPHRON_RESEND_KEY_FILE; for SMTP set ZYPHRON_SMTP_URL)")
	f.StringVar(&m.from, "mail-from", os.Getenv("ZYPHRON_MAIL_FROM"), "sender address (or ZYPHRON_MAIL_FROM)")
	f.StringVar(&m.to, "mail-to", os.Getenv("ZYPHRON_MAIL_TO"), "comma-separated recipients (or ZYPHRON_MAIL_TO)")
}

// notifierFrom builds the email notifier; no mailer configured means none.
func notifierFrom(m mailSettings) (*notify.Notifier, error) {
	var mailer notify.Mailer
	switch {
	case m.smtpURL != "" && m.resendKeyFile != "":
		return nil, errors.New("set either --smtp-url or --resend-key-file, not both")
	case m.smtpURL != "":
		mailer = &notify.SMTP{URL: m.smtpURL}
	case m.resendKeyFile != "":
		mailer = &notify.Resend{KeyFile: m.resendKeyFile}
	default:
		return nil, nil
	}
	split := func(s string) []string {
		var out []string
		for _, x := range strings.Split(s, ",") {
			if x = strings.TrimSpace(x); x != "" {
				out = append(out, x)
			}
		}
		return out
	}
	n := &notify.Notifier{Mailer: mailer, From: m.from, To: split(m.to), Kinds: split(m.events)}
	if n.From == "" || len(n.To) == 0 {
		return nil, errors.New("email needs --mail-from and --mail-to")
	}
	return n, nil
}

// emailStore holds the email settings: the settings file's when it has a
// mailer, or the ones made in the dashboard.
func emailStore(m mailSettings, box sealed.Box, d *db.DB) (*mailconf.Store, []string, error) {
	st := mailconf.NewStore(d, box)
	var kinds []string
	for _, k := range strings.Split(m.events, ",") {
		if k = strings.TrimSpace(k); k != "" {
			kinds = append(kinds, k)
		}
	}
	n, err := notifierFrom(m)
	if err != nil || n == nil {
		return st, kinds, err
	}
	st.OnHost = &mailconf.Settings{From: n.From, To: n.To, SMTPURL: m.smtpURL, ResendKeyFile: m.resendKeyFile}
	return st, kinds, nil
}

type pipelineSettings struct {
	buildkit, sources, localRepos, pushRegistry, pullRegistry string
}

// runner prepares the pipeline runner and the store that knows its runs.
func (p pipelineSettings) runner(d *db.DB, gh *github.Settings) (*pipeline.Runner, *ownRuns, error) {
	if err := os.MkdirAll(p.sources, 0o755); err != nil { //nolint:gosec // the agent reads checkouts from here
		return nil, nil, err
	}
	src := pipeline.Sources{Local: pipeline.LocalSource{Root: p.localRepos}}
	if gh != nil {
		src.GitHub = github.Source{Apps: gh}
	}
	own := &ownRuns{Store: pipeline.DBStore{DB: d}, db: d, sources: p.sources}
	return &pipeline.Runner{Store: own, Source: src,
		Jobs: pipeline.AgentJobs{DB: d}, Builder: build.Builder{Addr: p.buildkit}, SourceRoot: p.sources,
		PushRepo: p.pushRegistry, PullRepo: p.pullRegistry}, own, nil
}

// gitHubSettings turns GitHub on when the server has a public URL and a
// master key to seal the app's credentials with.
func gitHubSettings(publicURL, masterKeyFile string, d *db.DB, log *slog.Logger) (*github.Settings, error) {
	if publicURL == "" {
		log.Info("no public address: GitHub is off")
		return nil, nil
	}
	u, err := url.Parse(publicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("--public-url %q: want https://host", publicURL)
	}
	box, err := secret.Load(masterKeyFile)
	if err != nil {
		return nil, fmt.Errorf("GitHub needs the master key (zyphron server init writes it): %w", err)
	}
	return &github.Settings{Secrets: d, Box: box}, nil
}

// publicHost is the host of a dashboard URL that Caddy serves: https, on the
// standard port.
func publicHost(dashboard string) string {
	u, err := url.Parse(dashboard)
	if err != nil || u.Scheme != "https" || u.Port() != "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// hookStore is the webhook's view of the database and the app.
type hookStore struct {
	*db.DB
	*github.Settings
}

func (h hookStore) LinksForRepo(ctx context.Context, repo string) ([]github.Link, error) {
	links, err := h.DB.LinksForRepo(ctx, repo)
	out := make([]github.Link, 0, len(links))
	for _, l := range links {
		out = append(out, github.Link(l))
	}
	return out, err
}

// notifiers passes release events to each listener (email, GitHub).
type notifiers []api.Notifier

func (ns notifiers) Notify(evs []release.Event) {
	for _, n := range ns {
		n.Notify(evs)
	}
}

// freePreviewImages deletes a removed preview's images (its own repository
// in the registry); the registry's garbage collector frees the space.
func freePreviewImages(registryURL string, log *slog.Logger) func(ctx context.Context, project, service string) {
	if registryURL == "" {
		return nil
	}
	return func(ctx context.Context, project, service string) {
		if err := registry.Retain(ctx, registry.Client{Base: registryURL}, project+"/"+service, nil); err != nil {
			log.Error("free preview images", "project", project, "service", service, "err", err)
		}
	}
}

var previewEventRe = regexp.MustCompile(`-pr[0-9]+-`)

// noPreviews keeps preview releases out of email: they are in the feed and
// on the pull request.
type noPreviews struct{ n api.Notifier }

func (p noPreviews) Notify(evs []release.Event) {
	out := make([]release.Event, 0, len(evs))
	for _, e := range evs {
		if !previewEventRe.MatchString(e.Service) {
			out = append(out, e)
		}
	}
	if len(out) > 0 {
		p.n.Notify(out)
	}
}

// reportInterrupted tells the observer (GitHub) about runs a server stop cut
// off: the interrupted step and the ones after it.
func reportInterrupted(ctx context.Context, runs interface {
	GetRun(ctx context.Context, id string) (db.Run, error)
}, obs pipeline.Observer, ids []string) {
	for _, id := range ids {
		r, err := runs.GetRun(ctx, id)
		if err != nil {
			continue
		}
		run := pipeline.Run{ID: r.ID, SHA: r.SHA, Status: r.Status, Request: pipeline.Request{Project: r.Project,
			Service: r.Service, Trigger: r.Trigger, Ref: r.Ref, Branch: r.Branch, PR: r.PR, Repo: r.Repo}}
		cut := false
		for _, st := range r.Steps {
			cut = cut || st.Status == pipeline.StatusInterrupted
			if cut {
				obs.StepChanged(run, st.Name, st.Status)
			}
		}
	}
}

// runAgain starts the runs over that the last stop of the server cut off, once
// each. One that was releasing is left alone: the agent has the release. So is
// one whose branch has a newer run.
func runAgain(ctx context.Context, d interface {
	GetRun(ctx context.Context, id string) (db.Run, error)
	CutOffBefore(ctx context.Context, r db.Run) (bool, error)
	Replaced(ctx context.Context, r db.Run) (bool, error)
}, runs interface {
	Start(ctx context.Context, req pipeline.Request) (string, error)
}, ids []string, log *slog.Logger) {
	for _, id := range ids {
		r, err := d.GetRun(ctx, id)
		if err != nil {
			log.Error("read a run that was cut off", "run", id, "err", err)
			continue
		}
		if slices.ContainsFunc(r.Steps, func(s db.Step) bool { return s.Name == pipeline.StepRelease && s.Status == pipeline.StatusInterrupted }) {
			continue
		}
		if again, err := d.CutOffBefore(ctx, r); err != nil || again {
			log.Warn("a run was cut off and is not started again", "run", id, "twice", again, "err", err)
			continue
		}
		if newer, err := d.Replaced(ctx, r); err != nil || newer {
			log.Info("a run was cut off and is not started again", "run", id, "newer", newer, "err", err)
			continue
		}
		// Forced: its push was let in already, and may itself have gone back to a
		// commit that an earlier one replaced.
		next, err := runs.Start(ctx, pipeline.Request{Project: r.Project, Service: r.Service, Trigger: r.Trigger, Ref: r.Ref,
			Branch: r.Branch, PR: r.PR, Repo: r.Repo, Forced: true})
		if err != nil {
			log.Warn("a run was cut off and is not started again", "run", id, "err", err)
			continue
		}
		log.Info("started a run over that was cut off", "run", id, "as", next)
	}
}

// sealEnv makes the store seal service env with the master key, if it exists,
// and seals env written before it did. Without a key, env stays in the clear
// and the log says so.
func sealEnv(ctx context.Context, d interface {
	UseSealer(db.Sealer)
	SealPlainEnv(context.Context) (int, error)
}, keyFile string, log *slog.Logger) error {
	box, err := secret.Load(keyFile)
	if errors.Is(err, fs.ErrNotExist) {
		log.Warn("no master key: service env is stored unencrypted; `zyphron server init` writes one", "path", keyFile)
		return nil
	}
	if err != nil {
		return fmt.Errorf("master key: %w", err)
	}
	d.UseSealer(box)
	n, err := d.SealPlainEnv(ctx)
	if n > 0 {
		log.Info("sealed service env written before the master key existed", "services", n)
	}
	return err
}

// baseFrom is the install's naming. --public-ip without a --domain of the
// owner's own is the quick start: <project>.<ip-dashed>.sslip.io.
func baseFrom(domain string, domainSet bool, publicIPs string) (compile.Base, error) {
	var b compile.Base
	if strings.TrimSpace(publicIPs) != "" {
		for i, f := range strings.Split(publicIPs, ",") {
			ip, err := netip.ParseAddr(strings.TrimSpace(f))
			if err != nil || ip.IsUnspecified() {
				return b, fmt.Errorf("--public-ip %q: want the server's public IP addresses, comma separated", publicIPs)
			}
			if i == 0 {
				b.PublicIP = ip.Unmap()
			} else {
				b.OtherIPs = append(b.OtherIPs, ip.Unmap())
			}
		}
		if !domainSet {
			domain = ""
		}
	}
	b.Domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	return b, nil
}

// dnsConnection is the server's connection to Cloudflare; until one is made in
// the dashboard, the token of the host's `zyphron dns set cloudflare` serves.
func dnsConnection(base compile.Base, d *db.DB, keyFile string, host dnsconf.Paths, log *slog.Logger) *dnsconn.Conn {
	c := &dnsconn.Conn{Secrets: d, Base: base, API: os.Getenv("ZYPHRON_CLOUDFLARE_API")}
	if box, err := secret.Load(keyFile); err == nil {
		c.Box = box
	}
	c.Host = func() (string, bool) {
		s, tok, err := host.Load()
		if err != nil {
			log.Warn("the host's DNS settings", "err", err)
		}
		return tok, err == nil && s != nil && s.Provider.Name == "cloudflare"
	}
	return c
}

// domainPoller checks custom domains' DNS every minute and republishes the
// plan when one starts or stops being routed.
func domainPoller(base compile.Base, d *db.DB, n api.Notifier, rel api.Releaser, log *slog.Logger) *domains.Poller {
	v := domains.Verifier{Resolver: net.DefaultResolver, Base: base.Domain, Cloudflare: cloudflare.Contains}
	if ips := base.PublicIPs(); len(ips) > 0 {
		v.PublicIPs = ips
	} else {
		log.Warn("no --public-ip: custom domains verify only by CNAME to <project>.<domain>")
	}
	return &domains.Poller{Store: d, Verifier: v, Log: log, Publish: rel.Republish, Added: rel.DomainAdded(), Feed: recordAndNotify(d, n, log)}
}

// recordAndNotify puts events the server raises itself in the feed, then
// hands them to the notifiers.
func recordAndNotify(d *db.DB, n api.Notifier, log *slog.Logger) func(context.Context, []release.Event) {
	record := recordOrFail(d, n)
	return func(ctx context.Context, evs []release.Event) {
		if err := record(ctx, evs); err != nil {
			log.Error("record events", "err", err)
		}
	}
}

// recordOrFail is for who tries again.
func recordOrFail(d *db.DB, n api.Notifier) func(context.Context, []release.Event) error {
	return func(ctx context.Context, evs []release.Event) error {
		recorded, err := d.RecordEvents(ctx, evs)
		if err == nil {
			n.Notify(recorded)
		}
		return err
	}
}

// splitEnv is a comma-separated env var as a list (nil when unset).
func splitEnv(k string) []string {
	var out []string
	for _, x := range strings.Split(os.Getenv(k), ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}
