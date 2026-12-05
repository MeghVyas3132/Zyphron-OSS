package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestDNSSetWritesSettings(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "cf-token")
	if err := os.WriteFile(token, []byte("cf-s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings, secret := filepath.Join(dir, "dns.json"), filepath.Join(dir, "secrets", "dns-token")
	out, err := run(t, "dns", "set", "cloudflare", "--domain", "Zyphron.Art", "--token-file", token,
		"--settings-file", settings, "--secret-file", secret, "--caddy-image", "ghcr.io/meghvyas3132/zyphron-caddy:0.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "restart") {
		t.Fatalf("output %q", out)
	}
	s, tok, err := loadDNS(settings, secret)
	if err != nil || s == nil || s.Domain != "zyphron.art" || s.Provider.Name != "cloudflare" || tok != "cf-s3cret" {
		t.Fatalf("loaded %+v, %q, %v", s, tok, err)
	}
	b, _ := os.ReadFile(settings)
	if strings.Contains(string(b), "cf-s3cret") {
		t.Fatal("the token is in the settings file")
	}
	for _, p := range []string{settings, secret} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", p, fi.Mode(), err)
		}
	}
	// Unknown providers and secrets passed as settings are refused.
	if _, err := run(t, "dns", "set", "dnsimple", "--domain", "zyphron.art", "--token-file", token,
		"--settings-file", settings, "--secret-file", secret); err == nil {
		t.Fatal("unknown provider accepted")
	}
	if _, err := run(t, "dns", "set", "cloudflare", "--domain", "zyphron.art", "--token-file", token, "--setting", "api_token=x",
		"--settings-file", settings, "--secret-file", secret); err == nil {
		t.Fatal("secret as a setting accepted")
	}
	// No settings: no wildcard.
	if s, _, err := loadDNS(filepath.Join(dir, "none.json"), secret); s != nil || err != nil {
		t.Fatalf("missing settings: %+v, %v", s, err)
	}
}

// With DNS settings the agent runs Zyphron's Caddy build with the token in its
// environment; the rest of the system component is unchanged.
func TestDNSOverlayOnCaddy(t *testing.T) {
	sys := plan.Plan{Containers: []plan.Container{
		{Service: "zyphron-postgres", Image: "postgres:17-alpine", System: true},
		{Service: "zyphron-caddy", Image: "caddy:2.11-alpine", System: true, Env: map[string]string{"A": "1"}},
	}}
	s := &dnsSettings{Domain: "zyphron.art", CaddyImage: "ghcr.io/meghvyas3132/zyphron-caddy:0.1.0"}
	s.Provider.Name = "cloudflare"
	got, err := withDNS(sys, s, "cf-s3cret")
	if err != nil {
		t.Fatal(err)
	}
	c := got.Containers[1]
	if c.Image != s.CaddyImage || c.Env["ZYPHRON_DNS_API_TOKEN"] != "cf-s3cret" || c.Env["A"] != "1" {
		t.Fatalf("caddy %+v", c)
	}
	if sys.Containers[1].Image != "caddy:2.11-alpine" || sys.Containers[1].Env["ZYPHRON_DNS_API_TOKEN"] != "" {
		t.Fatal("the loaded system plan was changed in place")
	}
	if _, err := withDNS(plan.Plan{}, s, "x"); err == nil {
		t.Fatal("no Caddy component, yet DNS settings applied")
	}
}

// The server uses the token `zyphron dns set cloudflare` saved for the proxy
// switch; another provider (or none) means no switch.
func TestCloudflareFromDNSSettings(t *testing.T) {
	dir := t.TempDir()
	settings, secret := filepath.Join(dir, "dns.json"), filepath.Join(dir, "dns-token")
	if p, err := cloudflareFrom(settings, secret); p != nil || err != nil {
		t.Fatalf("no settings: %v, %v", p, err)
	}
	write := func(provider string) {
		b := `{"domain":"zyphron.art","provider":{"name":"` + provider + `"},"caddy_image":"x"}`
		if err := os.WriteFile(settings, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(secret, []byte("cf-s3cret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("hetzner")
	if p, err := cloudflareFrom(settings, secret); p != nil || err != nil {
		t.Fatalf("hetzner: %v, %v", p, err)
	}
	write("cloudflare")
	p, err := cloudflareFrom(settings, secret)
	if c, ok := p.(cloudflare.Client); err != nil || !ok || c.Token != "cf-s3cret" {
		t.Fatalf("cloudflare: %#v, %v", p, err)
	}
}
