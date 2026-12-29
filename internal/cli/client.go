package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// ownerClient calls the server API with the owner token.
type ownerClient struct {
	server, token, tokenFile string
}

func ownerFlags(cmd *cobra.Command) *ownerClient {
	c := &ownerClient{}
	cmd.Flags().StringVar(&c.server, "server", envOr("ZYPHRON_SERVER", "http://127.0.0.1:7800"), "server URL (or ZYPHRON_SERVER)")
	cmd.Flags().StringVar(&c.token, "token", "", "owner token (or ZYPHRON_TOKEN; prefer --token-file, argv is visible to every user)")
	cmd.Flags().StringVar(&c.tokenFile, "token-file", "", "file holding the owner token (or ZYPHRON_TOKEN_FILE)")
	return c
}

// ownerToken is the token given inline or the contents of file; without either,
// what the environment says. That is read here and is no flag's default: --help
// prints those.
func ownerToken(token, file string) (string, error) {
	if token == "" && file == "" {
		token, file = os.Getenv("ZYPHRON_TOKEN"), os.Getenv("ZYPHRON_TOKEN_FILE")
	}
	switch {
	case token != "" && file != "":
		return "", errors.New("give --token or --token-file (ZYPHRON_TOKEN or ZYPHRON_TOKEN_FILE), not both")
	case file != "":
		b, err := os.ReadFile(file) //nolint:gosec // an owner-given path
		if err != nil {
			return "", fmt.Errorf("owner token: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return token, nil
}

// call sends body (nil for none) and decodes a 2xx reply into out (nil to skip).
// Other replies become an error carrying the server's message.
func (c *ownerClient) call(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	tok, err := ownerToken(c.token, c.tokenFile)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.server, "/")+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return &serverError{Code: resp.StatusCode, msg: "server: " + e.Error}
		}
		return &serverError{Code: resp.StatusCode, msg: fmt.Sprintf("server: %s: %s", resp.Status, strings.TrimSpace(string(b)))}
	}
	if out == nil || len(b) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

// target splits "<project>/<service>".
func target(arg string) (project, service string, err error) {
	project, service, ok := strings.Cut(arg, "/")
	if !ok || project == "" || service == "" || strings.Contains(service, "/") {
		return "", "", errors.New("target must be <project>/<service>")
	}
	return project, service, nil
}

func servicePath(project, service string) string {
	return "/v1/projects/" + project + "/services/" + service
}

// serverError is a reply other than 2xx.
type serverError struct {
	Code int
	msg  string
}

func (e *serverError) Error() string { return e.msg }

// Status is the reply's HTTP status.
func (e *serverError) Status() int { return e.Code }
