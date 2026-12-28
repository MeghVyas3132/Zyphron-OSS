package domains

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

type fakeDNS struct {
	hosts  map[string][]string
	cnames map[string]string
}

func (f fakeDNS) LookupHost(_ context.Context, h string) ([]string, error) {
	if a, ok := f.hosts[h]; ok {
		return a, nil
	}
	return nil, errors.New("no such host")
}

func (f fakeDNS) LookupCNAME(_ context.Context, h string) (string, error) {
	if c, ok := f.cnames[h]; ok {
		return c, nil
	}
	return h + ".", nil // Go returns the name itself when there is no CNAME
}

func verifier(d fakeDNS) Verifier {
	return Verifier{Resolver: d, PublicIPs: []netip.Addr{netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("2001:db8::7")},
		Base: "zyphron.example", Cloudflare: func(a netip.Addr) bool { return netip.MustParsePrefix("104.16.0.0/13").Contains(a) }}
}

func TestVerifyARecord(t *testing.T) {
	v := verifier(fakeDNS{hosts: map[string][]string{"shop.example.com": {"203.0.113.7", "2001:db8::7"}}})
	if ok, why := v.Check(context.Background(), "shop.example.com", "shop", false); !ok {
		t.Fatalf("not verified: %s", why)
	}
}

func TestVerifyCNAME(t *testing.T) {
	v := verifier(fakeDNS{cnames: map[string]string{"www.example.com": "Shop.Zyphron.Example."},
		hosts: map[string][]string{"www.example.com": {"203.0.113.7"}}})
	if ok, why := v.Check(context.Background(), "www.example.com", "shop", false); !ok {
		t.Fatalf("not verified: %s", why)
	}
	// A CNAME to another name of this server is fine when it leads here: the
	// project's address may have changed since.
	if ok, why := v.Check(context.Background(), "www.example.com", "blog", false); !ok {
		t.Fatalf("not verified through another name of this server: %s", why)
	}
	v = verifier(fakeDNS{cnames: map[string]string{"www.example.com": "elsewhere.example.net."},
		hosts: map[string][]string{"www.example.com": {"198.51.100.9"}}})
	if ok, _ := v.Check(context.Background(), "www.example.com", "shop", false); ok {
		t.Fatal("verified although it leads elsewhere")
	}
}

func TestVerifyCloudflareOnlyWhenProxied(t *testing.T) {
	v := verifier(fakeDNS{hosts: map[string][]string{"shop.example.com": {"104.16.1.1"}}})
	ok, why := v.Check(context.Background(), "shop.example.com", "shop", false)
	if ok || !strings.Contains(why, "Cloudflare") {
		t.Fatalf("unproxied Cloudflare answer: %v %q", ok, why)
	}
	if ok, why := v.Check(context.Background(), "shop.example.com", "shop", true); !ok {
		t.Fatalf("proxied: %s", why)
	}
}

func TestVerifyWrongIPSaysWhich(t *testing.T) {
	v := verifier(fakeDNS{hosts: map[string][]string{"shop.example.com": {"198.51.100.9", "203.0.113.7"}}})
	ok, why := v.Check(context.Background(), "shop.example.com", "shop", false)
	if ok || !strings.Contains(why, "198.51.100.9") || !strings.Contains(why, "203.0.113.7") {
		t.Fatalf("got %v %q, want the stray and wanted addresses named", ok, why)
	}
	v = verifier(fakeDNS{})
	if ok, why := v.Check(context.Background(), "gone.example.com", "shop", false); ok || !strings.Contains(why, "no address") {
		t.Fatalf("no records: %v %q", ok, why)
	}
}

func TestDomainRecordForApex(t *testing.T) {
	ip := netip.MustParseAddr("203.0.113.7")
	cases := []struct{ host, typ, value string }{
		{"example.com", "A", "203.0.113.7"},
		{"example.co.uk", "A", "203.0.113.7"},
		{"shop.example.com", "CNAME", "shop.zyphron.example"},
		{"a.b.example.co.uk", "CNAME", "shop.zyphron.example"},
	}
	for _, c := range cases {
		r := RecordFor(c.host, "shop", "zyphron.example", ip)
		if r.Type != c.typ || r.Value != c.value || r.Name != c.host {
			t.Errorf("%s: %+v, want %s %s", c.host, r, c.typ, c.value)
		}
	}
	if r := RecordFor("example.com", "shop", "zyphron.example", netip.MustParseAddr("2001:db8::7")); r.Type != "AAAA" {
		t.Errorf("IPv6 apex: %+v", r)
	}
}

func TestNormalize(t *testing.T) {
	good := map[string]string{"Shop.Example.COM": "shop.example.com", "bücher.example": "xn--bcher-kva.example",
		"shop.example.com.": "shop.example.com"}
	for in, want := range good {
		if got, err := Normalize(in, "zyphron.example", nil); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "localhost", "203.0.113.7", "[2001:db8::1]", "*.example.com", "a..b.com",
		"zyphron.example", "shop.zyphron.example", "x.shop.zyphron.example", "-bad.example.com", "has space.com",
		strings.Repeat("a", 64) + ".com"} {
		if got, err := Normalize(bad, "zyphron.example", nil); err == nil {
			t.Errorf("Normalize(%q) = %q, want an error", bad, got)
		}
	}
}

// sslip.io and nip.io names resolve to whatever IP they spell, so one "verifies"
// for anybody, and the quick start's generated hosts live there.
func TestNormalizeRefusesWildcardDNSServices(t *testing.T) {
	here := []netip.Addr{netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("2001:db8::7")}
	for _, h := range []string{"shop.203-0-113-7.sslip.io", "a.203.0.113.7.nip.io", "SSLIP.IO"} {
		if _, err := Normalize(h, "", here); err == nil {
			t.Errorf("%s accepted", h)
		}
	}
	if _, err := Normalize("shop.example.com", "", here); err != nil {
		t.Fatal(err)
	}
	// An app that has run on such a name moves in with it.
	for h, ok := range map[string]bool{"203-0-113-7.nip.io": true, "shop.203.0.113.7.nip.io": true, "a.2001-db8--7.sslip.io": true,
		"203-0-113-70.nip.io": false, "1203-0-113-7.nip.io": false, "203-0-113-7.example.nip.io": false, "nip.io": false} {
		if _, err := Normalize(h, "zyphron.example", here); (err == nil) != ok {
			t.Errorf("%s: %v", h, err)
		}
	}
}
