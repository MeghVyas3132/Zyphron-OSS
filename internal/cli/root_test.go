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
