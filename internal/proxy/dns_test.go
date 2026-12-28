package proxy

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func wildcardOptions() Options {
	return Options{AutoHTTPS: true, ACME: ACME{Email: "ops@example.com"},
		Wildcard: &Wildcard{Domain: "zyphron.example", DNS: DNSProvider{Name: "cloudflare"}}}
}

// The base domain and its subdomains get one wildcard certificate by DNS-01;
// every other name falls through to the on-demand policy.
func TestWildcardPolicyComesFirst(t *testing.T) {
	b, err := BuildConfig(basicRoutes(), dockerDNS, wildcardOptions())
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					AutomaticHTTPS map[string]any `json:"automatic_https"`
				} `json:"servers"`
			} `json:"http"`
			TLS struct {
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
	if len(ps) != 2 || strings.Join(ps[0].Subjects, ",") != "*.zyphron.example,zyphron.example" || ps[0].OnDemand ||
		len(ps[1].Subjects) != 0 || !ps[1].OnDemand {
		t.Fatalf("policies %+v", ps)
	}
	iss, _ := json.Marshal(ps[0].Issuers)
	if !strings.Contains(string(iss), `"challenges":{"dns":{"provider":{"api_token":"{env.ZYPHRON_DNS_API_TOKEN}","name":"cloudflare"}}}`) ||
		!strings.Contains(string(iss), `"email":"ops@example.com"`) {
		t.Fatalf("wildcard issuer %s", iss)
	}
	// One wildcard certificate, not one per project name.
	if c.Apps.HTTP.Servers["zyphron"].AutomaticHTTPS["prefer_wildcard"] != true {
		t.Fatalf("site server %+v", c.Apps.HTTP.Servers["zyphron"])
	}
}

// Secrets reach Caddy through its environment; the config (which Caddy saves
// to disk) holds a placeholder.
func TestDNSSecretsNeverInline(t *testing.T) {
	o := wildcardOptions()
	o.Wildcard.DNS = DNSProvider{Name: "route53", Config: map[string]string{"access_key_id": "AKIAEXAMPLE", "region": "eu-west-1"}}
	b, err := BuildConfig(nil, dockerDNS, o)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"secret_access_key":"{env.ZYPHRON_DNS_SECRET_ACCESS_KEY}"`) || !strings.Contains(s, `"access_key_id":"AKIAEXAMPLE"`) {
		t.Fatalf("route53 provider in %s", s)
	}
	if env := o.Wildcard.DNS.SecretEnv(); env != "ZYPHRON_DNS_SECRET_ACCESS_KEY" {
		t.Fatalf("secret env %q", env)
	}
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
	if strings.Contains(string(b), "subjects") || strings.Contains(string(b), "prefer_wildcard") || strings.Contains(string(b), "dns") {
		t.Fatalf("wildcard without a provider: %s", b)
	}
}
