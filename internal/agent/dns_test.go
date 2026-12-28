package agent

import (
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
)

type wildProxy struct{ w *proxy.Wildcard }

func (p *wildProxy) SetWildcard(w *proxy.Wildcard) { p.w = w }

// A provider Caddy refuses must not hold up the routes: the configuration goes
// in with the provider before it, and the refusal is reported.
func TestDNSFallsBackWhenCaddyRefuses(t *testing.T) {
	dir := t.TempDir()
	k := &dnsconf.Keeper{Paths: dnsconf.Paths{Settings: filepath.Join(dir, "dns.json"), Secret: filepath.Join(dir, "dns"), Key: filepath.Join(dir, "key")},
		Dir: filepath.Join(dir, "caddy")}
	if _, err := secret.Generate(k.Key); err != nil {
		t.Fatal(err)
	}
	set := func(tok string) {
		if err := k.Save(dnsconf.Settings{Domain: "zyphron.example", Provider: proxy.DNSProvider{Name: "cloudflare"}}, tok); err != nil {
			t.Fatal(err)
		}
	}
	p := &wildProxy{}
	d := &dnsSync{keeper: k, proxy: p, log: slog.New(slog.DiscardHandler)}
	fine := func() error { return nil }

	set("good")
	if !d.sync(t.Context(), nil) || d.apply(fine) != nil || p.w == nil || d.err != nil {
		t.Fatalf("first provider: %+v, %v", p.w, d.err)
	}
	good := p.w
	time.Sleep(5 * time.Millisecond) // another file time
	set("bad-token")
	if !d.sync(t.Context(), nil) {
		t.Fatal("a new token is not noticed")
	}
	loads := 0
	refuse := func() error {
		loads++
		if p.w != good {
			return errors.New("invalid API token")
		}
		return nil
	}
	if err := d.apply(refuse); err != nil || loads != 2 || p.w != good || d.err == nil {
		t.Fatalf("refused: %v after %d loads, wildcard %+v, reported %v", err, loads, p.w, d.err)
	}
	if d.sync(t.Context(), nil) {
		t.Fatal("tried again at once")
	}
	// Later it is tried again, and works once Caddy accepts it.
	d.retryAt = time.Time{}
	if !d.sync(t.Context(), nil) || d.apply(fine) != nil || p.w == good || d.err != nil {
		t.Fatalf("second try: %+v, %v", p.w, d.err)
	}
	if d.sync(t.Context(), nil) {
		t.Fatal("nothing changed, yet Caddy is configured again")
	}
	// Caddy itself down is Caddy's error, not the provider's.
	time.Sleep(5 * time.Millisecond)
	set("another")
	d.sync(t.Context(), nil)
	if err := d.apply(func() error { return errors.New("connection refused") }); err == nil {
		t.Fatal("Caddy down went unnoticed")
	}
	if !d.sync(t.Context(), nil) || d.apply(fine) != nil || d.err != nil {
		t.Fatalf("after Caddy came back: %v", d.err)
	}
}
