package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/observe"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/usage"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/backup"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Caddy's admin endpoint: a Unix socket in a host directory bind-mounted into the
// Caddy container at the same path, so app containers cannot reach it.
const (
	defaultCaddyAdmin       = "unix:///run/zyphron/caddy/admin.sock"
	defaultServerSocket     = "/run/zyphron/caddy/server/http.sock"
	defaultCaddyAdminListen = "unix//run/zyphron/caddy/admin.sock"
	defaultCaddyProbe       = "unix:///run/zyphron/caddy/probe.sock"
	defaultCaddyProbeListen = "unix//run/zyphron/caddy/probe.sock"
)

func newAgentCmd() *cobra.Command {
	var profile string
	var server, tokenFile, state, systemPath, caddyAdmin, caddyListen, caddyProbe, caddyProbeListen, accessLog, jobSources string
	var interval time.Duration
	var httpPort, httpsPort int
	var autoHTTPS bool
	var askListen string
	var acme proxy.ACME
	var dnsSettingsPath, dnsSecretPath, masterKeyPath, dnsDir string
	var mail mailSettings
	var ballastFloor int
	var internalListen, backupConfig, serverSocket string
	var diskPaths []string
	var heal, clean bool
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run the node agent: keep this host matching the plan",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
			system, err := agent.LoadSystemProfile(systemPath, profile)
			if err != nil {
				return err
			}
			rt, err := runtime.NewDocker()
			if err != nil {
				return err
			}
			defer func() { _ = rt.Close() }()
			rt.IPv6Network = edgeNetwork(system)
			if len(diskPaths) == 0 {
				diskPaths = []string{dataRoot(ctx, rt), "/var/lib/zyphron"}
			}
			// The token file may not exist yet (before `zyphron server init`): the agent
			// then enforces system components only and picks the token up when it appears.
			cfg := agent.Config{ServerURL: server, TokenFile: tokenFile, StatePath: state,
				Interval: interval, Runtime: rt, System: system, Edge: caddyComponent, Logger: log, Jobs: rt, JobSourceRoot: jobSources}
			if backupConfig != "" {
				cfg.Backups = &backup.Scheduler{ConfigPath: backupConfig, ManagedPath: filepath.Join(filepath.Dir(state), "backup.yaml"), StatePath: filepath.Join(filepath.Dir(state), "backup.json"), Docker: rt, Log: log}
			}
			if caddyAdmin != "" {
				cfg.DNS = &dnsconf.Keeper{Paths: dnsconf.Paths{Settings: dnsSettingsPath, Secret: dnsSecretPath, Key: masterKeyPath}, Dir: dnsDir, Refused: caddyLacks(system, dnsDir)}
				cfg.Proxy = &proxy.Applier{
					Client: proxy.Client{Admin: caddyAdmin},
					UpstreamAddr: func(s string, p int) string {
						if s == agent.DashboardUpstream {
							return "unix/" + serverSocket
						}
						return fmt.Sprintf("%s:%d", s, p)
					},
					Options: proxy.Options{Proxies: inFront(autoHTTPS, askListen), AdminListen: caddyListen, HTTPPort: httpPort, HTTPSPort: httpsPort,
						AutoHTTPS: autoHTTPS, ACME: acme, CloudflareRanges: cloudflareRanges(), InternalListen: internalListen, AskListen: askListen, AccessLog: true, AccessLogFile: accessLog, ProbeListen: caddyProbeListen},
				}
				if serverSocket != "" {
					cfg.Door = &agent.Door{Path: serverSocket, Log: log}
				}
				cfg.AccessLog = accessLog
				if caddyProbe != "" && caddyProbeListen != "" {
					cfg.Probe = proxy.Prober{Addr: caddyProbe}
				}
			}
			// The self-deploy keeper's failures are emailed from here: the server
			// that would send them may be the broken one.
			mail.events = ""
			n, err := notifierFrom(mail)
			if err != nil {
				return err
			}
			if n != nil {
				cfg.Mail = n.Send
			} else {
				cfg.Email = &mailconf.Keeper{Path: filepath.Join(filepath.Dir(state), "email"), Key: masterKeyPath}
				cfg.Mail = cfg.Email.Send
			}
			if ballastFloor < 0 || ballastFloor > 90 {
				return fmt.Errorf("--ballast-floor-percent %d: want 0 (off) to 90", ballastFloor)
			}
			if autoHTTPS {
				cfg.Certs = &agent.CertChecker{Addr: fmt.Sprintf("127.0.0.1:%d", httpsPort)}
			}
			cfg.Pressure = &resources.Pressure{Host: resources.ProcHost{}, Paths: diskPaths, StatePath: filepath.Join(filepath.Dir(state), "host.json")}
			cfg.Usage = &usage.Recorder{Paths: diskPaths}
			cfg.Monitor = &observe.Monitor{Dir: filepath.Join(filepath.Dir(filepath.Dir(state)), "monitoring"), RT: rt, Memory: resources.ProcHost{}.Memory, Log: log}
			if heal {
				cfg.Care = &agent.Caretaker{}
			}
			cfg.Reboot = &agent.Rebooter{RT: rt, StatePath: filepath.Join(filepath.Dir(state), "reboot.json"), Needed: resources.ProcHost{}.RebootNeeded, Log: log}
			cfg.Presence = &agent.Presence{Path: filepath.Join(filepath.Dir(state), "presence.json"), Planned: cfg.Reboot.Planned, Log: log}
			cfg.Updates = newUpdates(state, log)
			edge := fmt.Sprintf("127.0.0.1:%d", httpPort)
			if autoHTTPS {
				edge = fmt.Sprintf("127.0.0.1:%d", httpsPort)
			}
			cfg.Drills = &agent.Drills{Memory: resources.ProcHost{}.Memory, Pressure: resources.ProcHost{}.CPUPressureNow, Visit: agent.Visitor(edge, autoHTTPS)}
			if clean {
				cfg.Clean = &agent.Cleaner{RT: rt, StatePath: filepath.Join(filepath.Dir(state), "images.json"), Log: log}
				rt.OnPull, rt.OnUse = cfg.Clean.Pulled, cfg.Clean.Used
			}
			if self, err := os.Executable(); err == nil {
				cfg.Ballast = &resources.Ballast{Runtime: rt, FloorPercent: ballastFloor, Binary: self}
			} else if ballastFloor > 0 {
				return fmt.Errorf("ballast: the agent's own binary: %w", err)
			}
			log.Info("zyphron agent starting", "server", server, "state", state, "system_components", len(system.Containers))
			return agent.Run(ctx, cfg)
		},
	}
	f := cmd.Flags()
	f.StringVar(&server, "server", "http://127.0.0.1:7800", "server URL")
	f.StringVar(&tokenFile, "token-file", "/etc/zyphron/agent.token", "file holding the agent token")
	f.StringVar(&state, "state", "/var/lib/zyphron/agent/plan.json", "where the last plan is kept")
	f.StringVar(&systemPath, "system", agent.DefaultSystemPath, "bootstrap components file (missing = none)")
	f.StringVar(&profile, "profile", envOr("ZYPHRON_PROFILE", agent.ProfileFull), "install profile: lite runs no BuildKit and no registry, full runs everything (or ZYPHRON_PROFILE)")
	f.StringVar(&backupConfig, "backup-config", backup.DefaultConfigPath, `backup settings: the agent backs up on their schedule (missing or "" = no backups)`)
	f.DurationVar(&interval, "interval", 15*time.Second, "reconcile interval")
	f.StringVar(&caddyAdmin, "caddy-admin", defaultCaddyAdmin, `Caddy admin endpoint as the agent reaches it ("" = don't manage Caddy)`)
	f.StringVar(&caddyListen, "caddy-admin-listen", defaultCaddyAdminListen, "Caddy admin listen address as Caddy sees it")
	f.StringVar(&caddyProbe, "caddy-probe", defaultCaddyProbe, `Caddy's readiness-probe endpoint as the agent reaches it ("" = container health only)`)
	f.StringVar(&caddyProbeListen, "caddy-probe-listen", defaultCaddyProbeListen, "Caddy's readiness-probe listen address as Caddy sees it (never a public address)")
	f.StringVar(&serverSocket, "caddy-server-socket", defaultServerSocket, `where Caddy reaches the server for the dashboard's address: a socket the agent makes, at the same path on the host and in the Caddy container ("" = that address is not served)`)
	f.IntVar(&httpPort, "caddy-http-port", 80, "port Caddy serves HTTP on")
	f.IntVar(&httpsPort, "caddy-https-port", 443, "port Caddy serves HTTPS on")
	f.StringVar(&accessLog, "caddy-access-log", "/var/log/zyphron/caddy/access.log",
		"Caddy's access log, at the same path on the host and in the Caddy container (release analysis)")
	f.StringVar(&jobSources, "job-sources", "/var/lib/zyphron/sources", `checkouts the server may hand to jobs live under this directory ("" = refuse them)`)
	f.BoolVar(&autoHTTPS, "caddy-https", true, "let Caddy obtain certificates and redirect HTTP to HTTPS")
	f.StringVar(&askListen, "caddy-ask-listen", "", "where Caddy answers the on-demand certificate check (default 127.0.0.1:7801 with --caddy-https); with --caddy-https=false, for an edge in front that terminates TLS")
	f.StringVar(&dnsSettingsPath, "dns-settings", defaultDNSSettings, "DNS-01 settings written by `zyphron dns set` (missing: one certificate per name)")
	f.StringVar(&dnsSecretPath, "dns-secret", defaultDNSSecret, "the DNS provider's sealed secret, written by `zyphron dns set`")
	addMailFlags(f, &mail)
	f.StringVar(&masterKeyPath, "master-key-file", defaultMasterKey, "key that opens the DNS provider's secret")
	f.StringVar(&dnsDir, "caddy-secrets", "/var/lib/zyphron/caddy", "directory, at the same path on the host and in the Caddy container, for the DNS provider's secret")
	defFloor, _ := strconv.Atoi(os.Getenv("ZYPHRON_BALLAST_FLOOR_PERCENT"))
	f.IntVar(&ballastFloor, "ballast-floor-percent", defFloor, "keep host memory use at least this percent of total with a ballast that yields to real use (0: off); for hosts that reclaim idle machines (or ZYPHRON_BALLAST_FLOOR_PERCENT)")
	f.BoolVar(&heal, "care", true, "watch live services: restart a copy that stops answering, and report what a restart does not fix")
	f.BoolVar(&clean, "clean-images", true, "remove images this agent pulled once nothing has needed them for a week (a day while the disk is filling)")
	f.StringSliceVar(&diskPaths, "watch-disk", nil, "filesystems to warn about when under 10 % free (default where Docker keeps its data, and /var/lib/zyphron)")
	f.StringVar(&internalListen, "caddy-internal-listen", os.Getenv("ZYPHRON_CADDY_INTERNAL_LISTEN"), "with the server in a container (self-deploy): where Caddy serves the server's route for the agent, e.g. :7800, published on 127.0.0.1:7800 (or ZYPHRON_CADDY_INTERNAL_LISTEN)")
	f.StringVar(&acme.CA, "acme-ca", os.Getenv("ZYPHRON_ACME_CA"), "ACME directory URL certificates come from (default: Let's Encrypt, then ZeroSSL) (or ZYPHRON_ACME_CA)")
	f.StringVar(&acme.Email, "acme-email", os.Getenv("ZYPHRON_ACME_EMAIL"), "contact for the ACME account: certificate expiry notices (or ZYPHRON_ACME_EMAIL)")
	cmd.AddCommand(newAgentUpgradeCmd())
	return cmd
}

// dataRoot is where Docker keeps images and volumes; its default place when it
// does not answer (at boot, before Docker is up).
func dataRoot(ctx context.Context, rt *runtime.Docker) string {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		if root, err := rt.DataRoot(ctx); err == nil && root != "" {
			return root
		}
		select {
		case <-ctx.Done():
			return "/var/lib/docker"
		case <-time.After(time.Second):
		}
	}
}

func cloudflareRanges() []string {
	var out []string
	for _, p := range cloudflare.Ranges() {
		out = append(out, p.String())
	}
	return out
}

// caddyLacks says why Caddy cannot read files in dir: "" when it can, or when
// the system file runs no Caddy to know of.
func caddyLacks(system plan.Plan, dir string) string {
	for _, c := range system.Containers {
		if c.Service != caddyComponent {
			continue
		}
		for _, m := range c.Volumes {
			if m.Source == dir && m.Target == dir {
				return ""
			}
		}
		return fmt.Sprintf("Caddy cannot read %s: add {source: %s, target: %s, read_only: true} to the volumes of %s in system.yaml, then restart the agent", dir, dir, dir, caddyComponent)
	}
	return ""
}

// edgeNetwork is the network Caddy's published ports are on, "" without Caddy.
func edgeNetwork(system plan.Plan) string {
	for _, c := range system.Containers {
		if c.Service == caddyComponent && len(c.Networks) > 0 {
			return c.Networks[0]
		}
	}
	return ""
}

// inFront are the addresses of the proxy that ends TLS for this Caddy, which
// then has no certificates of its own and answers which it may get: a container
// on one of Docker's networks (deploy/staging).
func inFront(autoHTTPS bool, askListen string) []string {
	if autoHTTPS || askListen == "" {
		return nil
	}
	return []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fd00::/8"}
}
