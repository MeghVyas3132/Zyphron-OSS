package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
)

func TestDNSSetWritesSettings(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "cf-token")
	if err := os.WriteFile(token, []byte("cf-s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, secret := filepath.Join(dir, "dns.json"), filepath.Join(dir, "secrets", "dns-token")
	key := testKey(t, dir)
	paths := dnsPaths{settings: settings, secret: secret, key: key}
	out, err := run(t, "dns", "set", "cloudflare", "--domain", "Zyphron.Example", "--token-file", token,
		"--settings-file", settings, "--secret-file", secret, "--master-key-file", key, "--caddy-image", "ghcr.io/meghvyas3132/zyphron-caddy:0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "restart") {
		t.Fatalf("output %q", out)
	}
	s, tok, err := loadDNS(paths)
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
	if s, _, err := loadDNS(dnsPaths{settings: filepath.Join(dir, "none.json"), secret: secret, key: key}); s != nil || err != nil {
		t.Fatalf("missing settings: %+v, %v", s, err)
	}
}

// With DNS settings the agent runs Zyphron's Caddy build. The token reaches
// it through an env file the agent writes, never through the plan (which is
// stored, diffed and logged); a new token still changes the spec.
func TestDNSOverlayOnCaddy(t *testing.T) {
	sys := plan.Plan{Containers: []plan.Container{
		{Service: "zyphron-postgres", Image: "postgres:17-alpine", System: true},
		{Service: "zyphron-caddy", Image: "caddy:2.11-alpine", System: true, Env: map[string]string{"A": "1"}},
	}}
	s := &dnsSettings{Domain: "zyphron.example", CaddyImage: "ghcr.io/meghvyas3132/zyphron-caddy:0.1.0"}
	s.Provider.Name = "cloudflare"
	run := t.TempDir()
	got, err := withDNS(sys, s, "cf-s3cret", run)
	if err != nil {
		t.Fatal(err)
	}
	c := got.Containers[1]
	if c.Image != s.CaddyImage || c.Env["A"] != "1" || c.EnvFile == "" {
		t.Fatalf("caddy %+v", c)
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "cf-s3cret") {
		t.Fatalf("the token is in the plan: %s", b)
	}
	env, err := os.ReadFile(c.EnvFile)
	if err != nil || string(env) != "ZYPHRON_DNS_API_TOKEN=cf-s3cret\n" {
		t.Fatalf("env file %q, %v", env, err)
	}
	if fi, _ := os.Stat(c.EnvFile); fi.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode %v", fi.Mode())
	}
	rotated, _ := withDNS(sys, s, "cf-n3w", run)
	if rotated.Containers[1].SpecHash() == c.SpecHash() {
		t.Fatal("a new token does not recreate Caddy")
	}
	if sys.Containers[1].Image != "caddy:2.11-alpine" || sys.Containers[1].EnvFile != "" {
		t.Fatal("the loaded system plan was changed in place")
	}
	if _, err := withDNS(plan.Plan{}, s, "x", run); err == nil {
		t.Fatal("no Caddy component, yet DNS settings applied")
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

// The server uses the token `zyphron dns set cloudflare` saved for the proxy
// switch; another provider (or none) means no switch.
func TestCloudflareFromDNSSettings(t *testing.T) {
	dir := t.TempDir()
	settings, secretPath := filepath.Join(dir, "dns.json"), filepath.Join(dir, "dns-token")
	paths := dnsPaths{settings: settings, secret: secretPath, key: testKey(t, dir)}
	box, err := secret.Load(paths.key)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := cloudflareFrom(paths); p != nil || err != nil {
		t.Fatalf("no settings: %v, %v", p, err)
	}
	write := func(provider string) {
		b := `{"domain":"zyphron.example","provider":{"name":"` + provider + `"},"caddy_image":"x"}`
		if err := os.WriteFile(settings, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		sealed, err := box.Seal([]byte("cf-s3cret"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(secretPath, sealed, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("hetzner")
	if p, err := cloudflareFrom(paths); p != nil || err != nil {
		t.Fatalf("hetzner: %v, %v", p, err)
	}
	write("cloudflare")
	p, err := cloudflareFrom(paths)
	if c, ok := p.(cloudflare.Client); err != nil || !ok || c.Token != "cf-s3cret" {
		t.Fatalf("cloudflare: %#v, %v", p, err)
	}
}
