package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
)

func TestVersionCommandPrintsVersion(t *testing.T) {
	root := NewRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"version"})

	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "zyphron") || !strings.Contains(got, version.Version) {
		t.Fatalf("version output %q does not contain zyphron and %q", got, version.Version)
	}
}

// The agent passes the ACME CA and contact to Caddy; empty means Caddy's
// defaults (Let's Encrypt, then ZeroSSL).
func TestAgentACMEFlags(t *testing.T) {
	cmd, _, err := NewRoot().Find([]string{"agent"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"acme-ca", "acme-email"} {
		f := cmd.Flags().Lookup(name)
		if f == nil || f.DefValue != "" {
			t.Fatalf("flag %s: %+v", name, f)
		}
	}
}

// Without --version the upgrade asks the server; if it cannot, it says how to
// name one.
func TestAgentUpgradeNeedsAVersion(t *testing.T) {
	_, err := run(t, "agent", "upgrade", "--server", "http://127.0.0.1:1", "--token-file", "/nonexistent")
	if err == nil || !strings.Contains(err.Error(), "--version") {
		t.Fatalf("%v", err)
	}
}

func TestWatchNeedsServerAndToken(t *testing.T) {
	t.Setenv("ZYPHRON_SERVER", "")
	if _, err := run(t, "watch", "--token-file", "/nonexistent"); err == nil || !strings.Contains(err.Error(), "--server") {
		t.Fatalf("no server: %v", err)
	}
	if _, err := run(t, "watch", "--server", "https://zyphron.example", "--token-file", "/nonexistent"); err == nil ||
		!strings.Contains(err.Error(), "--kind watch") {
		t.Fatalf("no token: %v", err)
	}
}

func TestTokenCreateRefusesUnknownKind(t *testing.T) {
	if _, err := run(t, "server", "token", "create", "--kind", "admin"); err == nil || !strings.Contains(err.Error(), "owner, agent or watch") {
		t.Fatalf("unknown kind: %v", err)
	}
}
