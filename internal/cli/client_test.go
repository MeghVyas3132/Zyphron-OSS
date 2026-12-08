package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
