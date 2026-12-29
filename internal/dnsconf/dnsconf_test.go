package dnsconf

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
)

func keeper(t *testing.T) *Keeper {
	t.Helper()
	dir := t.TempDir()
	p := Paths{Settings: filepath.Join(dir, "dns.json"), Secret: filepath.Join(dir, "s", "dns"), Key: filepath.Join(dir, "key")}
	if _, err := secret.Generate(p.Key); err != nil {
		t.Fatal(err)
	}
	return &Keeper{Paths: p, Dir: filepath.Join(dir, "caddy")}
}

func TestKeeperFollowsTheServer(t *testing.T) {
	k := keeper(t)
	ctx := t.Context()
	asked := 0
	fetch := func(rev, tok string) func(context.Context) (Secret, error) {
		return func(context.Context) (Secret, error) {
			asked++
			return Secret{Settings: Settings{Domain: "zyphron.example", Provider: proxy.DNSProvider{Name: "cloudflare"}, Rev: rev}, Secret: tok}, nil
		}
	}
	sync := func(want *plan.DNS, f func(context.Context) (Secret, error)) (*proxy.Wildcard, bool) {
		t.Helper()
		w, changed, err := k.Sync(ctx, want, f)
		if err != nil {
			t.Fatal(err)
		}
		return w, changed
	}
	if w, _ := sync(nil, nil); w != nil {
		t.Fatalf("nothing set: %+v", w)
	}
	one := &plan.DNS{Domain: "zyphron.example", Rev: "1"}
	w1, changed := sync(one, fetch("1", "tok-1"))
	if b, err := os.ReadFile(w1.SecretFile); !changed || err != nil || string(b) != "tok-1" {
		t.Fatalf("changed %v, file %q, %v", changed, b, err)
	}
	if fi, _ := os.Stat(w1.SecretFile); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if _, changed := sync(one, fetch("1", "tok-1")); changed || asked != 1 {
		t.Fatalf("the same again: changed %v, asked %d times", changed, asked)
	}
	// The server away: the wildcard in use stays.
	two := &plan.DNS{Domain: "zyphron.example", Rev: "2"}
	if w, changed, err := k.Sync(ctx, two, func(context.Context) (Secret, error) { return Secret{}, errors.New("down") }); err == nil || changed || w != w1 {
		t.Fatalf("server down: %+v, %v, %v", w, changed, err)
	}
	// A new token has a new file name, so Caddy sees a new configuration. The old
	// file stays until Caddy uses the new one.
	w2, _ := sync(two, fetch("2", "tok-2"))
	if w2.SecretFile == w1.SecretFile {
		t.Fatal("the file's name does not change with the token")
	}
	if _, err := os.Stat(w1.SecretFile); err != nil {
		t.Fatal("the old secret went before Caddy left it")
	}
	if err := k.Clean(); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(k.Dir, "*")); len(left) != 1 || left[0] != w2.SecretFile {
		t.Fatalf("after cleaning: %v", left)
	}
	// An agent restart needs no server.
	again := &Keeper{Paths: k.Paths, Dir: k.Dir}
	if w, changed, err := again.Sync(ctx, two, nil); err != nil || !changed || w.SecretFile != w2.SecretFile {
		t.Fatalf("after a restart: %+v, %v, %v", w, changed, err)
	}
	if w, changed := sync(&plan.DNS{Rev: "off"}, nil); w != nil || !changed {
		t.Fatalf("disconnected: %+v", w)
	}
}

func TestKeeperKeepsTheHostsSettings(t *testing.T) {
	k := keeper(t)
	if err := k.Save(Settings{Domain: "zyphron.example", Provider: proxy.DNSProvider{Name: "hetzner"}}, "host-tok"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []*plan.DNS{nil, {Rev: "off"}} { // never connected; disconnected on the server
		if w, _, err := k.Sync(t.Context(), want, nil); err != nil || w == nil || w.DNS.Name != "hetzner" {
			t.Fatalf("%+v: %+v, %v", want, w, err)
		}
	}
	// A Caddy that cannot read the file is not given one.
	r := &Keeper{Paths: k.Paths, Dir: k.Dir, Refused: "Caddy lacks the mount"}
	if w, _, err := r.Sync(t.Context(), nil, nil); err == nil || w != nil || !strings.Contains(err.Error(), "mount") {
		t.Fatalf("%+v, %v", w, err)
	}
}

// A restart while the server is away keeps the wildcard the host has, and another
// base domain is asked for although the token is the same.
func TestKeeperRestartsWithoutTheServer(t *testing.T) {
	k := keeper(t)
	ctx := t.Context()
	give := func(domain, rev string) func(context.Context) (Secret, error) {
		return func(context.Context) (Secret, error) {
			return Secret{Settings: Settings{Domain: domain, Provider: proxy.DNSProvider{Name: "cloudflare"}, Rev: rev}, Secret: "tok"}, nil
		}
	}
	if _, _, err := k.Sync(ctx, &plan.DNS{Domain: "zyphron.example", Rev: "1"}, give("zyphron.example", "1")); err != nil {
		t.Fatal(err)
	}
	again := &Keeper{Paths: k.Paths, Dir: k.Dir}
	w, changed, err := again.Sync(ctx, &plan.DNS{Domain: "zyphron.example", Rev: "2"}, func(context.Context) (Secret, error) { return Secret{}, errors.New("down") })
	if err == nil || !changed || w == nil || w.Domain != "zyphron.example" {
		t.Fatalf("%+v, %v, %v", w, changed, err)
	}
	w, _, err = again.Sync(ctx, &plan.DNS{Domain: "new.example", Rev: "1"}, give("new.example", "1"))
	if err != nil || w.Domain != "new.example" {
		t.Fatalf("%+v, %v", w, err)
	}
}
