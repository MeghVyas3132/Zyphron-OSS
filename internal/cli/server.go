package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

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
	var rawDB, dbPasswordFile, listen string
	open := func(ctx context.Context) (*db.DB, error) {
		u, err := dbURL(rawDB, dbPasswordFile)
		if err != nil {
			return nil, err
		}
		return db.Open(ctx, u)
	}
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the Zyphron server (API, state, scheduler)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
			d, err := open(ctx)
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
	defDB := os.Getenv("ZYPHRON_DB")
	if defDB == "" {
		defDB = defaultDB
	}
	cmd.PersistentFlags().StringVar(&rawDB, "db", defDB, "Postgres URL without the password (or ZYPHRON_DB)")
	cmd.PersistentFlags().StringVar(&dbPasswordFile, "db-password-file", "", "file holding the Postgres password (e.g. /etc/zyphron/secrets/postgres-password)")
	cmd.Flags().StringVar(&listen, "listen", "127.0.0.1:7800", "listen address")

	var agentTokenFile string
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Create the database schema, print a new owner token and write or print an agent token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := open(cmd.Context())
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
	cmd.AddCommand(initCmd)
	return cmd
}
