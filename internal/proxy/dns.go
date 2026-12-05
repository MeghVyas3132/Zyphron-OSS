package proxy

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Wildcard gets one certificate for the base domain and all its subdomains by
// the ACME DNS-01 challenge, through the owner's DNS provider.
type Wildcard struct {
	Domain string
	DNS    DNSProvider
}

// DNSProvider is a caddy-dns module and its settings. Config holds the
// non-secret settings; the secret reaches Caddy as the environment variable
// SecretEnv names, never in the config.
type DNSProvider struct {
	Name   string            `json:"name"`
	Config map[string]string `json:"config,omitempty"`
}

// ErrDNSProvider wraps every reason a provider setting is refused.
var ErrDNSProvider = errors.New("dns provider")

type providerSpec struct {
	secret   string   // the module's field for the API secret
	required []string // other fields it cannot do without
	optional []string
}

// providers are the caddy-dns modules in Zyphron's Caddy build
// (deploy/caddy/Dockerfile): only those released in the last 18 months.
var providers = map[string]providerSpec{
	"cloudflare": {secret: "api_token"},
	"route53":    {secret: "secret_access_key", required: []string{"access_key_id", "region"}, optional: []string{"hosted_zone_id"}},
	"hetzner":    {secret: "api_token"},
	"desec":      {secret: "token"},
	"gandi":      {secret: "bearer_token", optional: []string{"sharing_id"}},
	"namecheap":  {secret: "api_key", required: []string{"user", "client_ip"}, optional: []string{"api_endpoint"}},
}

// Providers lists the supported provider names.
func Providers() []string { return slices.Sorted(maps.Keys(providers)) }

// Validate refuses unknown providers, unknown or secret settings in Config and
// missing required ones.
func (p DNSProvider) Validate() error {
	spec, ok := providers[p.Name]
	if !ok {
		return fmt.Errorf("%w: %q is not supported (supported: %s)", ErrDNSProvider, p.Name, strings.Join(Providers(), ", "))
	}
	for k := range p.Config {
		if k == spec.secret {
			return fmt.Errorf("%w: %s %s is the secret: pass it in the token file, not as a setting", ErrDNSProvider, p.Name, k)
		}
		if !slices.Contains(spec.required, k) && !slices.Contains(spec.optional, k) {
			return fmt.Errorf("%w: %s has no setting %q (settings: %s)", ErrDNSProvider, p.Name, k,
				strings.Join(append(slices.Clone(spec.required), spec.optional...), ", "))
		}
	}
	for _, k := range spec.required {
		if p.Config[k] == "" {
			return fmt.Errorf("%w: %s needs %s", ErrDNSProvider, p.Name, k)
		}
	}
	return nil
}

// SecretEnv is the environment variable Caddy reads the provider's secret from.
func (p DNSProvider) SecretEnv() string {
	return "ZYPHRON_DNS_" + strings.ToUpper(providers[p.Name].secret)
}

func (p DNSProvider) caddyJSON() map[string]any {
	m := map[string]any{"name": p.Name, providers[p.Name].secret: "{env." + p.SecretEnv() + "}"}
	for k, v := range p.Config {
		m[k] = v
	}
	return m
}

func wildcardPolicy(w Wildcard, a ACME) map[string]any {
	iss := acmeIssuer(a)
	iss["module"] = "acme"
	iss["challenges"] = map[string]any{"dns": map[string]any{"provider": w.DNS.caddyJSON()}}
	return map[string]any{"subjects": []string{"*." + w.Domain, w.Domain}, "issuers": []any{iss}}
}
