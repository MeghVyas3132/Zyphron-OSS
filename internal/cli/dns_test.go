package cli

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
)

func TestDNSSetWritesSettings(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "cf-token")
	if err := os.WriteFile(token, []byte("cf-s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, secret := filepath.Join(dir, "dns.json"), filepath.Join(dir, "secrets", "dns-token")
	key := testKey(t, dir)
	paths := dnsconf.Paths{Settings: settings, Secret: secret, Key: key}
	out, err := run(t, "dns", "set", "cloudflare", "--domain", "Zyphron.Example", "--token-file", token,
		"--settings-file", settings, "--secret-file", secret, "--master-key-file", key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "*.zyphron.example") {
		t.Fatalf("output %q", out)
	}
	s, tok, err := paths.Load()
	if err != nil || s == nil || s.Domain != "zyphron.example" || s.Provider.Name != "cloudflare" || tok != "cf-s3cret" {
		t.Fatalf("loaded %+v, %q, %v", s, tok, err)
	}
	// Sealed at rest, like every other credential.
	for _, p := range []string{settings, secret} {
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "cf-s3cret") {
			t.Fatalf("the token is readable in %s", p)
		}
	}
	for _, p := range []string{settings, secret} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", p, fi.Mode(), err)
		}
	}
	// Unknown providers and secrets passed as settings are refused.
	if _, err := run(t, "dns", "set", "dnsimple", "--domain", "zyphron.example", "--token-file", token,
		"--settings-file", settings, "--secret-file", secret, "--master-key-file", key); err == nil {
		t.Fatal("unknown provider accepted")
	}
	if _, err := run(t, "dns", "set", "cloudflare", "--domain", "zyphron.example", "--token-file", token, "--setting", "api_token=x",
		"--settings-file", settings, "--secret-file", secret, "--master-key-file", key); err == nil {
		t.Fatal("secret as a setting accepted")
	}
	// No settings: no wildcard.
	if s, _, err := (dnsconf.Paths{Settings: filepath.Join(dir, "none.json"), Secret: secret, Key: key}).Load(); s != nil || err != nil {
		t.Fatalf("missing settings: %+v, %v", s, err)
	}
}

func testKey(t *testing.T, dir string) string {
	t.Helper()
	key := filepath.Join(dir, "master.key")
	if _, err := secret.Generate(key); err != nil {
		t.Fatal(err)
	}
	return key
}

// The server uses the token `zyphron dns set cloudflare` saved until Cloudflare
// is connected in the dashboard; another provider (or none) is not Cloudflare.
func TestServerUsesTheHostsToken(t *testing.T) {
	dir := t.TempDir()
	paths := dnsconf.Paths{Settings: filepath.Join(dir, "dns.json"), Secret: filepath.Join(dir, "dns-token"), Key: testKey(t, dir)}
	conn := dnsConnection(compile.Base{Domain: "zyphron.example"}, nil, paths.Key, paths, slog.New(slog.DiscardHandler))
	conn.Secrets = nil
	if _, err := conn.Client(t.Context()); !errors.Is(err, dnsconn.ErrNotConnected) {
		t.Fatalf("no settings: %v", err)
	}
	save := func(name string, config map[string]string) {
		if err := paths.Save(dnsconf.Settings{Domain: "zyphron.example", Provider: proxy.DNSProvider{Name: name, Config: config}}, "cf-s3cret"); err != nil {
			t.Fatal(err)
		}
	}
	save("hetzner", nil)
	if _, err := conn.Client(t.Context()); !errors.Is(err, dnsconn.ErrNotConnected) {
		t.Fatalf("hetzner: %v", err)
	}
	save("cloudflare", nil)
	if c, err := conn.Client(t.Context()); err != nil || c.Token != "cf-s3cret" {
		t.Fatalf("cloudflare: %#v, %v", c, err)
	}
}
