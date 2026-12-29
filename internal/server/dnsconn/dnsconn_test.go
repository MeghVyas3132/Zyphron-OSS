package dnsconn

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare/cftest"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

const token = "cf-token-0123456789-0123456789-012345"

type store map[string][]byte

func (s store) PutSecret(_ context.Context, n string, b []byte) error { s[n] = b; return nil }
func (s store) Secret(_ context.Context, n string) ([]byte, error) {
	if b, ok := s[n]; ok {
		return b, nil
	}
	return nil, compile.ErrNotFound
}

type box struct{}

func (box) Seal(b []byte) ([]byte, error) { return []byte("x" + string(b)), nil }
func (box) Open(b []byte) ([]byte, error) { return b[1:], nil }

type names map[string][]string

func (n names) LookupHost(_ context.Context, h string) ([]string, error) {
	if a, ok := n[h]; ok {
		return a, nil
	}
	if a, ok := n["*"]; ok {
		return a, nil
	}
	return nil, errors.New("no such host")
}

func conn(api *cftest.API, s store) *Conn {
	return &Conn{Secrets: s, Box: box{}, Base: compile.Base{Domain: "zyphron.example", PublicIP: netip.MustParseAddr("203.0.113.7")}, API: api.URL}
}

func TestConnect(t *testing.T) {
	api := cftest.New(t, token, "zyphron.example")
	s := store{}
	c := conn(api, s)
	ctx := t.Context()
	if p, err := c.Plan(ctx); p != nil || err != nil {
		t.Fatalf("never connected: %+v, %v", p, err)
	}

	// Whatever is wrong is said, and nothing is stored.
	refused := func(what, tok, why string) {
		t.Helper()
		if err := c.Connect(ctx, tok); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), why) || len(s) != 0 {
			t.Fatalf("%s: %v, stored %d", what, err, len(s))
		}
	}
	refused("a word", "hello", "not a Cloudflare API token")
	refused("another token", strings.ToUpper(token), "Invalid access token")
	api.Put("zyphron.example", cloudflare.Record{Type: "A", Name: "*.zyphron.example", Content: "198.51.100.9"})
	refused("somebody's wildcard", token, "198.51.100.9")
	c.Base.Domain = "elsewhere.example"
	refused("another zone", token, "cannot see elsewhere.example")
	c.Base.Domain = ""
	refused("no domain", token, "no base domain")
	c.Base = compile.Base{Domain: "zyphron.example"}
	refused("no address", token, "public address")

	api = cftest.New(t, token, "zyphron.example")
	c = conn(api, s)
	api.Refuse("Authentication error")
	refused("a read-only token", token, "may not edit")
	api.Refuse("")
	if err := c.Connect(ctx, " "+token+"\n"); err != nil {
		t.Fatal(err)
	}
	p, err := c.Plan(ctx)
	if err != nil || p == nil || p.Domain != "zyphron.example" || p.Rev == "" {
		t.Fatalf("plan %+v, %v", p, err)
	}
	// After a restart it is all still there.
	c = conn(api, s)
	if a, err := c.ForAgent(ctx); err != nil || a.Secret != token || a.Rev != p.Rev || a.Provider.Name != "cloudflare" {
		t.Fatalf("for the agent: %+v, %v", a, err)
	}
	if st, err := c.Status(ctx); err != nil || !st.Connected || !st.WildcardOK || st.OnHost {
		t.Fatalf("status %+v, %v", st, err)
	}
	if err := c.Connect(ctx, token); err != nil { // again, to renew
		t.Fatal(err)
	}
	if p2, _ := c.Plan(ctx); p2.Rev == p.Rev {
		t.Fatal("connecting again keeps the revision: the agent would not fetch the new token")
	}
	if err := c.Disconnect(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.Plan(ctx); p == nil || p.Domain != "" {
		t.Fatalf("disconnected plan %+v", p)
	}
	if err := c.Disconnect(ctx); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("twice: %v", err)
	}
}

func TestInUse(t *testing.T) {
	ctx := t.Context()
	// Without Cloudflare the public DNS answers.
	c := &Conn{Base: compile.Base{Domain: "zyphron.example", PublicIP: netip.MustParseAddr("203.0.113.7")},
		Resolver: names{"live.zyphron.example": {"198.51.100.9"}, "*": {"192.0.2.1"}, "here.zyphron.example": {"203.0.113.7"}}}
	for host, used := range map[string]bool{"live.zyphron.example": true, "new.zyphron.example": false, "here.zyphron.example": false} {
		if why, err := c.InUse(ctx, host); err != nil || (why != "") != used {
			t.Errorf("%s: %q, %v", host, why, err)
		}
	}
	api := cftest.New(t, token, "zyphron.example")
	c = conn(api, store{})
	if err := c.Connect(ctx, token); err != nil {
		t.Fatal(err)
	}
	api.Put("zyphron.example", cloudflare.Record{Type: "CNAME", Name: "live.zyphron.example", Content: "a.example.net"})
	if why, err := c.InUse(ctx, "live.zyphron.example"); err != nil || !strings.Contains(why, "a.example.net") {
		t.Fatalf("%q, %v", why, err)
	}
	if why, err := c.InUse(ctx, "new.zyphron.example"); err != nil || why != "" {
		t.Fatalf("%q, %v", why, err)
	}
}

// Another Zyphron's record in the same zone is somebody else's.
func TestAnotherServersRecordsStay(t *testing.T) {
	api := cftest.New(t, token, "zyphron.example")
	ctx := t.Context()
	a := conn(api, store{})
	if err := a.Connect(ctx, token); err != nil {
		t.Fatal(err)
	}
	b := conn(api, store{})
	b.Base.PublicIP = netip.MustParseAddr("198.51.100.4")
	if err := b.Connect(ctx, token); !errors.Is(err, ErrRefused) || api.At("*.zyphron.example") != "A 203.0.113.7" {
		t.Fatalf("%v, now %s", err, api.At("*.zyphron.example"))
	}
	// Its own it moves with it, also after it was disconnected.
	if err := a.Disconnect(ctx); err != nil {
		t.Fatal(err)
	}
	a.Base.PublicIP = netip.MustParseAddr("198.51.100.5")
	if err := a.Connect(ctx, token); err != nil || api.At("*.zyphron.example") != "A 198.51.100.5" {
		t.Fatalf("%v, now %s", err, api.At("*.zyphron.example"))
	}
}
