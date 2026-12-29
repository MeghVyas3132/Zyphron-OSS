package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// The owner token can come from a file, keeping it out of argv (ps shows
// argv to every user on the host).
func TestOwnerTokenFromFile(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "owner.token")
	if err := os.WriteFile(f, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &ownerClient{server: srv.URL, tokenFile: f}
	if err := c.call(context.Background(), "GET", "/v1/events", nil, nil); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer s3cret" {
		t.Fatalf("Authorization %q", got)
	}
	c = &ownerClient{server: srv.URL, token: "a", tokenFile: f}
	if err := c.call(context.Background(), "GET", "/v1/events", nil, nil); err == nil {
		t.Fatal("both --token and --token-file accepted")
	}
}

// --help is pasted into chats and kept in CI logs: no command's may show the
// token of the environment, which is still the one used.
func TestHelpDoesNotPrintTheToken(t *testing.T) {
	t.Setenv("ZYPHRON_TOKEN", "zy_owner_topsecret")
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if strings.Contains(c.UsageString(), "topsecret") {
			t.Errorf("%s --help prints it", c.CommandPath())
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRoot())

	if tok, err := ownerToken("", ""); err != nil || tok != "zy_owner_topsecret" {
		t.Errorf("%q, %v", tok, err)
	}
	if tok, err := ownerToken("given", ""); err != nil || tok != "given" {
		t.Errorf("%q, %v", tok, err)
	}
	f := filepath.Join(t.TempDir(), "owner.token")
	if err := os.WriteFile(f, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := ownerToken("", f); err != nil || tok != "s3cret" {
		t.Errorf("--token-file with ZYPHRON_TOKEN set: %q, %v", tok, err)
	}
}
