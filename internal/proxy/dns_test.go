package proxy

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func wildcardOptions() Options {
	return Options{AutoHTTPS: true, ACME: ACME{Email: "ops@example.com"},
		Wildcard: &Wildcard{Domain: "zyphron.example", DNS: DNSProvider{Name: "cloudflare"}, SecretFile: "/var/lib/zyphron/caddy/dns-1"}} //nolint:gosec // a path
}

// The base domain and its subdomains get one wildcard certificate by DNS-01;
// every other name falls through to the on-demand policy.
func TestWildcardPolicyComesFirst(t *testing.T) {
	routes := append(basicRoutes(), plan.Route{Hosts: []string{"new.zyphron.example", "www.example.com"}, Upstreams: []plan.Upstream{{Service: "new", Port: 80, Weight: 1}}})
	b, err := BuildConfig(routes, dockerDNS, wildcardOptions())
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Apps struct {
			TLS struct {
				Certificates struct {
					Automate []string `json:"automate"`
				} `json:"certificates"`
				Automation struct {
					Policies []struct {
						Subjects []string         `json:"subjects"`
						OnDemand bool             `json:"on_demand"`
						Issuers  []map[string]any `json:"issuers"`
					} `json:"policies"`
				} `json:"automation"`
			} `json:"tls"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	ps := c.Apps.TLS.Automation.Policies
	// First the names under the domain that are served: they get a certificate of
	// their own while the wildcard's is missing.
	if own := ps[0]; !slices.Contains(own.Subjects, "new.zyphron.example") || slices.Contains(own.Subjects, "www.example.com") || !own.OnDemand {
		t.Fatalf("names under the domain %+v", own)
	}
	ps = ps[1:]
	if len(ps) != 2 || strings.Join(ps[0].Subjects, ",") != "*.zyphron.example,zyphron.example" || ps[0].OnDemand ||
		len(ps[1].Subjects) != 0 || !ps[1].OnDemand {
		t.Fatalf("policies %+v", ps)
	}
	iss, _ := json.Marshal(ps[0].Issuers)
	if !strings.Contains(string(iss), `"challenges":{"dns":{"provider":{"api_token":"{file./var/lib/zyphron/caddy/dns-1}","name":"cloudflare"}}}`) ||
		!strings.Contains(string(iss), `"email":"ops@example.com"`) {
		t.Fatalf("wildcard issuer %s", iss)
	}
	// Caddy gets the wildcard certificate by itself, before anybody visits.
	if got := strings.Join(c.Apps.TLS.Certificates.Automate, ","); got != "*.zyphron.example,zyphron.example" {
		t.Fatalf("automated: %q", got)
	}
}

// Secrets reach Caddy in a file; the config (which Caddy saves
// to disk) holds a placeholder.
func TestDNSSecretsNeverInline(t *testing.T) {
	o := wildcardOptions()
	o.Wildcard.DNS = DNSProvider{Name: "route53", Config: map[string]string{"access_key_id": "AKIAEXAMPLE", "region": "eu-west-1"}}
	b, err := BuildConfig(nil, dockerDNS, o)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"secret_access_key":"{file./var/lib/zyphron/caddy/dns-1}"`) || !strings.Contains(s, `"access_key_id":"AKIAEXAMPLE"`) {
		t.Fatalf("route53 provider in %s", s)
	}
	o.Wildcard.SecretFile = ""
	if _, err := BuildConfig(nil, dockerDNS, o); !errors.Is(err, ErrDNSProvider) {
		t.Fatalf("no secret file: %v", err)
	}
	o.Wildcard.SecretFile = "/var/lib/zyphron/caddy/dns-1"
	// A secret passed as plain config is refused rather than written inline.
	o.Wildcard.DNS.Config["secret_access_key"] = "s3cr3t"
	if _, err := BuildConfig(nil, dockerDNS, o); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("inline secret: %v", err)
	}
}

func TestUnknownProviderRefused(t *testing.T) {
	for _, p := range []DNSProvider{
		{Name: "dnsimple"},
		{Name: "cloudflare", Config: map[string]string{"zone": "x"}},
		{Name: "route53", Config: map[string]string{"region": "eu-west-1"}}, // access_key_id missing
	} {
		if err := p.Validate(); !errors.Is(err, ErrDNSProvider) {
			t.Fatalf("%+v: %v", p, err)
		}
	}
	for _, name := range Providers() {
		if name == "" {
			t.Fatal("empty provider name")
		}
	}
	if err := (DNSProvider{Name: "hetzner"}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestNoProviderMeansNoWildcard(t *testing.T) {
	b, err := BuildConfig(basicRoutes(), dockerDNS, Options{AutoHTTPS: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "subjects") || strings.Contains(string(b), "automate") || strings.Contains(string(b), "dns") {
		t.Fatalf("wildcard without a provider: %s", b)
	}
}
