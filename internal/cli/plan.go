package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func newPlanCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "plan", Short: "Work with node plans"}
	var file, server, token, tokenFile string
	apply := &cobra.Command{
		Use:   "apply",
		Short: "Store a plan on the server as the next revision",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPut, strings.TrimRight(server, "/")+"/v1/plan", bytes.NewReader(body))
			if err != nil {
				return err
			}
			tok, err := ownerToken(token, tokenFile)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
			if err != nil {
				return err
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			if resp.StatusCode != http.StatusCreated {
				return fmt.Errorf("server: %s: %s", resp.Status, strings.TrimSpace(string(b)))
			}
			var out struct{ Revision int64 }
			if err := json.Unmarshal(b, &out); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "stored as revision %d\n", out.Revision)
			return err
		},
	}
	apply.Flags().StringVarP(&file, "file", "f", "", "plan JSON file")
	apply.Flags().StringVar(&server, "server", envOr("ZYPHRON_SERVER", "http://127.0.0.1:7800"), "server URL")
	apply.Flags().StringVar(&token, "token", os.Getenv("ZYPHRON_TOKEN"), "owner token (or ZYPHRON_TOKEN; prefer --token-file)")
	apply.Flags().StringVar(&tokenFile, "token-file", os.Getenv("ZYPHRON_TOKEN_FILE"), "file holding the owner token (or ZYPHRON_TOKEN_FILE)")
	_ = apply.MarkFlagRequired("file")
	cmd.AddCommand(apply)
	return cmd
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
