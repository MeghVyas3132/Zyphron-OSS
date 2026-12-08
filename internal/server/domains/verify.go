// Package domains checks that custom domains point at this server before
// Zyphron routes them or asks for their certificates.
package domains

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// Resolver is the part of net.Resolver the checks use.
type Resolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
	LookupCNAME(ctx context.Context, host string) (string, error)
}

// Verifier decides whether a hostname points at this server.
type Verifier struct {
	Resolver   Resolver
	PublicIPs  []netip.Addr // the server's public addresses
	Base       string       // base domain: a CNAME to <project>.<Base> counts
	Cloudflare func(netip.Addr) bool
}

// Check reports whether host reaches this server for project, and why not.
// A Cloudflare address counts only while the project's proxy switch is on.
func (v Verifier) Check(ctx context.Context, host, project string, proxied bool) (bool, string) {
	want := project + "." + v.Base
	if c, err := v.Resolver.LookupCNAME(ctx, host); err == nil {
		c = strings.ToLower(strings.TrimSuffix(c, "."))
		if c == want {
			return true, "CNAME to " + want
		}
		if strings.HasSuffix(c, "."+v.Base) {
			return false, fmt.Sprintf("%s is a CNAME to %s, another name on this server (want %s)", host, c, want)
		}
	}
	raw, err := v.Resolver.LookupHost(ctx, host)
	if err != nil || len(raw) == 0 {
		return false, fmt.Sprintf("%s has no address records yet (want %s)", host, v.wanted(want))
	}
	var stray, cf []string
	for _, s := range raw {
		a, err := netip.ParseAddr(s)
		if err != nil {
			stray = append(stray, s)
			continue
		}
		a = a.Unmap()
		switch {
		case slices.Contains(v.PublicIPs, a):
		case v.Cloudflare != nil && v.Cloudflare(a):
			cf = append(cf, s)
		default:
			stray = append(stray, s)
		}
	}
	switch {
	case len(stray) > 0:
		return false, fmt.Sprintf("%s resolves to %s, which is not this server (want %s)", host,
			strings.Join(stray, ", "), v.wanted(want))
	case len(cf) > 0 && !proxied:
		return false, fmt.Sprintf("%s resolves to Cloudflare's proxy (%s): turn on the project's Cloudflare switch, "+
			"or set the record to DNS only", host, strings.Join(cf, ", "))
	case len(cf) > 0:
		return true, "proxied by Cloudflare"
	}
	return true, "address records point at this server"
}

func (v Verifier) wanted(cname string) string {
	ips := make([]string, 0, len(v.PublicIPs))
	for _, a := range v.PublicIPs {
		ips = append(ips, a.String())
	}
	return "a CNAME to " + cname + " or address records " + strings.Join(ips, ", ")
}

// Record is the DNS record the owner creates for a custom domain.
type Record struct {
	Type  string `json:"type"` // A, AAAA or CNAME
	Name  string `json:"name"`
	Value string `json:"value"`
}

// RecordFor is a CNAME to <project>.<base>, or an address record for an apex
// domain (which cannot hold a CNAME).
func RecordFor(host, project, base string, ip netip.Addr) Record {
	if apex, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil && apex == host {
		t := "A"
		if ip.Is6() && !ip.Is4In6() {
			t = "AAAA"
		}
		return Record{Type: t, Name: host, Value: ip.Unmap().String()}
	}
	return Record{Type: "CNAME", Name: host, Value: project + "." + base}
}

// ErrInvalid wraps every reason a hostname is refused.
var ErrInvalid = errors.New("invalid domain")

var profile = idna.New(idna.MapForLookup(), idna.Transitional(false), idna.BidiRule(), idna.StrictDomainName(true))

// Normalize lowercases host, converts it to its ASCII (punycode) form and
// refuses what cannot be a custom domain: IPs, single labels, wildcards and
// names under the base domain, which are Zyphron's own.
func Normalize(host, base string) (string, error) {
	h := strings.TrimSuffix(strings.TrimSpace(host), ".")
	if h == "" {
		return "", fmt.Errorf("%w: empty", ErrInvalid)
	}
	if _, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		return "", fmt.Errorf("%w: %s is an IP address, not a domain", ErrInvalid, host)
	}
	if strings.Contains(h, "*") {
		return "", fmt.Errorf("%w: wildcards are not supported (%s)", ErrInvalid, host)
	}
	a, err := profile.ToASCII(h)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrInvalid, host, err)
	}
	if !strings.Contains(a, ".") {
		return "", fmt.Errorf("%w: %s has a single label", ErrInvalid, host)
	}
	for _, l := range strings.Split(a, ".") {
		if l == "" || len(l) > 63 {
			return "", fmt.Errorf("%w: %s has an empty or too long label", ErrInvalid, host)
		}
	}
	for _, w := range []string{"sslip.io", "nip.io"} {
		if a == w || strings.HasSuffix(a, "."+w) {
			return "", fmt.Errorf("%w: %s is under %s, which resolves to any IP it spells (and holds the quick start's names)", ErrInvalid, host, w)
		}
	}
	if b := strings.ToLower(base); b != "" && (a == b || strings.HasSuffix(a, "."+b)) {
		return "", fmt.Errorf("%w: %s is under the base domain %s, whose names Zyphron assigns", ErrInvalid, host, base)
	}
	return a, nil
}
