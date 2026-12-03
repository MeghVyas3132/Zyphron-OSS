package cli

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func newAgentCmd() *cobra.Command {
	var server, tokenFile, state, caddyAdmin string
	var interval time.Duration
	var httpPort int
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run the node agent: keep this host matching the plan",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
			tok, err := os.ReadFile(tokenFile)
			if err != nil {
				return fmt.Errorf("read token file: %w", err)
			}
			rt, err := runtime.NewDocker()
			if err != nil {
				return err
			}
			defer rt.Close()
			cfg := agent.Config{ServerURL: server, Token: strings.TrimSpace(string(tok)), StatePath: state,
				Interval: interval, Runtime: rt, Logger: log}
			if caddyAdmin != "" {
				cfg.Proxy = proxy.Applier{
					Client:       proxy.Client{Admin: caddyAdmin},
					UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
					Options:      proxy.Options{AdminListen: strings.TrimPrefix(strings.TrimPrefix(caddyAdmin, "http://"), "https://"), HTTPPort: httpPort, AccessLog: true},
				}
			}
			log.Info("zyphron agent starting", "server", server, "state", state)
			return agent.Run(ctx, cfg)
		},
	}
	cmd.Flags().StringVar(&server, "server", "http://127.0.0.1:7800", "server URL")
	cmd.Flags().StringVar(&tokenFile, "token-file", "/etc/zyphron/agent.token", "file holding the agent token")
	cmd.Flags().StringVar(&state, "state", "/var/lib/zyphron/agent/plan.json", "where the last plan is kept")
	cmd.Flags().DurationVar(&interval, "interval", 15*time.Second, "reconcile interval")
	cmd.Flags().StringVar(&caddyAdmin, "caddy-admin", "", "Caddy admin URL, e.g. http://127.0.0.1:2019 (empty: don't manage Caddy)")
	cmd.Flags().IntVar(&httpPort, "caddy-http-port", 80, "port Caddy serves HTTP on")
	return cmd
}
