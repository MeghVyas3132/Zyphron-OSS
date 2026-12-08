package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/watch"
)

// newWatchCmd runs the outside-in watcher on another machine: it probes every
// site the server routes, sends heartbeats, and emails the owner itself when
// the server cannot be reached.
func newWatchCmd() *cobra.Command {
	var server, tokenFile, cache string
	var mail mailSettings
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Probe Zyphron's sites from another machine and email when the server is unreachable",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if server == "" {
				return errors.New("--server is required (the server's public https URL)")
			}
			b, err := os.ReadFile(tokenFile)
			if err != nil {
				return fmt.Errorf("read watch token: %w (create one with `zyphron server token create --kind watch`)", err)
			}
			w := &watch.Watcher{Server: server, Token: strings.TrimSpace(string(b)), Cache: cache,
				Log: slog.New(slog.NewJSONHandler(os.Stderr, nil))}
			n, err := notifierFrom(mail)
			if err != nil {
				return err
			}
			if n != nil {
				w.Mailer, w.From, w.To = n.Mailer, n.From, n.To
			} else {
				w.Log.Warn("no email configured: the watcher can only log when the server is unreachable")
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			w.Run(ctx)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&server, "server", os.Getenv("ZYPHRON_SERVER"), "the server's public URL (or ZYPHRON_SERVER)")
	f.StringVar(&tokenFile, "token-file", "/etc/zyphron/watch.token", "file holding a watch token")
	f.StringVar(&cache, "cache", "/var/lib/zyphron-watch/targets.json", "where targets are kept, so probing goes on while the server is down")
	addMailFlags(f, &mail)
	return cmd
}
