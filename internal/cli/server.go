package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

func newServerCmd() *cobra.Command {
	var dbURL, listen string
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the Zyphron server (API, state, scheduler)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
			d, err := db.Open(ctx, dbURL)
			if err != nil {
				return err
			}
			defer d.Close()
			if err := d.Migrate(ctx); err != nil {
				return err
			}
			srv := &http.Server{Addr: listen, Handler: api.New(d, log), ReadHeaderTimeout: 10 * time.Second}
			errc := make(chan error, 1)
			go func() { errc <- srv.ListenAndServe() }()
			log.Info("zyphron server listening", "addr", listen)
			select {
			case err := <-errc:
				return err
			case <-ctx.Done():
			}
			shutdown, cancel := context.WithTimeout(context.Background(), 70*time.Second) // long polls last up to 60s
			defer cancel()
			if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	cmd.PersistentFlags().StringVar(&dbURL, "db", os.Getenv("ZYPHRON_DB"), "Postgres URL (or ZYPHRON_DB)")
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:7800", "listen address")

	cmd.AddCommand(&cobra.Command{
		Use:   "init",
		Short: "Create the database schema and print a new owner token and agent token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := db.Open(cmd.Context(), dbURL)
			if err != nil {
				return err
			}
			defer d.Close()
			if err := d.Migrate(cmd.Context()); err != nil {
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
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"Owner token (shown once, keep it safe): %s\nAgent token (put in the agent's token file): %s\n", owner, agent)
			return err
		},
	})
	return cmd
}
