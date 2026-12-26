package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
)

const (
	defaultDNSSettings = "/etc/zyphron/dns.json"
	defaultDNSSecret   = "/etc/zyphron/secrets/dns-token" //nolint:gosec // a path, not a credential
	caddyComponent     = "zyphron-caddy"
)

// dnsSettings is how the agent gets a wildcard certificate for the base
// domain: written by `zyphron dns set`, read by the agent at start. The
// provider's secret is in its own file.
type dnsSettings struct {
	Domain     string            `json:"domain"`
	Provider   proxy.DNSProvider `json:"provider"`
	CaddyImage string            `json:"caddy_image"`
}

// dnsPaths is where `zyphron dns set` keeps the settings and the sealed
// provider secret, and the key that opens it.
type dnsPaths struct{ settings, secret, key string }

// loadDNS returns the settings and the provider secret, or nil when DNS-01 is
// not set up.
func loadDNS(p dnsPaths) (*dnsSettings, string, error) {
	b, err := os.ReadFile(p.settings) //nolint:gosec // an owner-given path
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var s dnsSettings
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, "", fmt.Errorf("%s: %w", p.settings, err)
	}
	if err := s.Provider.Validate(); err != nil {
		return nil, "", fmt.Errorf("%s: %w", p.settings, err)
	}
	sealed, err := os.ReadFile(p.secret) //nolint:gosec // an owner-given path
	if err != nil {
		return nil, "", fmt.Errorf("DNS provider secret: %w", err)
	}
	box, err := secret.Load(p.key)
	if err != nil {
		return nil, "", fmt.Errorf("DNS provider secret: %w", err)
	}
	tok, err := box.Open(sealed)
	if err != nil {
		return nil, "", fmt.Errorf("DNS provider secret %s: %w (written by `zyphron dns set` with another master key?)", p.secret, err)
	}
	return &s, string(tok), nil
}

// withDNS runs Zyphron's Caddy build in place of the system Caddy, with the
// provider secret in an env file under runDir (tmpfs) rather than in the plan,
// which is stored and logged. The env carries a digest of the secret so a new
// token recreates Caddy.
func withDNS(system plan.Plan, s *dnsSettings, secretValue, runDir string) (plan.Plan, error) {
	out := system
	out.Containers = slices.Clone(system.Containers)
	for i, c := range out.Containers {
		if c.Service != caddyComponent {
			continue
		}
		if strings.ContainsAny(secretValue, "\r\n") {
			return out, errors.New("the DNS provider secret spans lines")
		}
		envFile := filepath.Join(runDir, "caddy-dns.env")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			return out, err
		}
		if err := writeFileAtomic(envFile, []byte(s.Provider.SecretEnv()+"="+secretValue+"\n"), 0o600); err != nil {
			return out, err
		}
		sum := sha256.Sum256([]byte(secretValue))
		c.Image = s.CaddyImage
		c.Env = maps.Clone(c.Env)
		if c.Env == nil {
			c.Env = map[string]string{}
		}
		c.Env["ZYPHRON_DNS_SECRET_REV"] = hex.EncodeToString(sum[:6])
		c.EnvFile = envFile
		out.Containers[i] = c
		return out, nil
	}
	return out, fmt.Errorf("DNS settings need the %s system component in system.yaml", caddyComponent)
}

// writeFileAtomic writes b to path with mode perm through a rename, so no
// reader sees half a file and an existing file's mode does not carry over.
func writeFileAtomic(path string, b []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func newDNSCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "dns", Short: "Wildcard certificates for the base domain through your DNS provider"}
	var domain, tokenFile, settingsFile, secretFile, image, keyFile string
	var settings []string
	set := &cobra.Command{
		Use:   "set <provider>",
		Short: "Get one wildcard certificate for the base domain by DNS-01 (run on the server host)",
		Long: `Get one certificate for <domain> and *.<domain> by the ACME DNS-01 challenge,
through your DNS provider's API, instead of one per name. The token needs
permission to edit the zone's DNS records (Cloudflare: Zone.DNS edit, for
that zone only). Providers: ` + strings.Join(proxy.Providers(), ", ") + `.
The token is sealed with the master key (like every stored credential);
restart the agent after.`,
		Args: cobra.ExactArgs(1),
	}
	f := set.Flags()
	f.StringVar(&domain, "domain", "", "the base domain (required)")
	f.StringVar(&tokenFile, "token-file", "", "file holding the provider's API token or secret key (required)")
	f.StringArrayVar(&settings, "setting", nil, "provider setting KEY=VALUE, e.g. region=eu-west-1 for route53 (repeatable)")
	f.StringVar(&image, "caddy-image", "ghcr.io/meghvyas3132/zyphron-caddy:"+version.Version, "Caddy image with the DNS modules")
	f.StringVar(&settingsFile, "settings-file", defaultDNSSettings, "where the agent reads DNS settings")
	f.StringVar(&secretFile, "secret-file", defaultDNSSecret, "where the agent reads the provider secret")
	f.StringVar(&keyFile, "master-key-file", defaultMasterKey, "key that seals the secret (written by server init)")
	set.RunE = func(cmd *cobra.Command, args []string) error {
		domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
		if domain == "" || tokenFile == "" {
			return errors.New("--domain and --token-file are required")
		}
		p := proxy.DNSProvider{Name: args[0]}
		for _, kv := range settings {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("--setting %q: want KEY=VALUE", kv)
			}
			if p.Config == nil {
				p.Config = map[string]string{}
			}
			p.Config[k] = v
		}
		if err := p.Validate(); err != nil {
			return err
		}
		tok, err := os.ReadFile(tokenFile) //nolint:gosec // an owner-given path
		if err != nil {
			return err
		}
		if strings.TrimSpace(string(tok)) == "" {
			return fmt.Errorf("%s is empty", tokenFile)
		}
		s, err := json.MarshalIndent(dnsSettings{Domain: domain, Provider: p, CaddyImage: image}, "", "  ")
		if err != nil {
			return err
		}
		box, err := secret.Load(keyFile)
		if err != nil {
			return fmt.Errorf("%w (run `zyphron server init` first)", err)
		}
		sealed, err := box.Seal([]byte(strings.TrimSpace(string(tok))))
		if err != nil {
			return err
		}
		for path, b := range map[string][]byte{secretFile: sealed, settingsFile: s} {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			if err := writeFileAtomic(path, b, 0o600); err != nil {
				return err
			}
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Saved. Now restart the agent: sudo systemctl restart zyphron-agent\n"+
			"Caddy is replaced then, so sites do not answer for a moment (deploy/edge-handover avoids that).\n"+
			"It runs %s and gets one certificate for %s and *.%s.\n", image, domain, domain)
		return nil
	}
	unset := &cobra.Command{Use: "unset", Short: "Go back to one certificate per name", Args: cobra.NoArgs}
	unset.Flags().StringVar(&settingsFile, "settings-file", defaultDNSSettings, "where the agent reads DNS settings")
	unset.Flags().StringVar(&secretFile, "secret-file", defaultDNSSecret, "where the agent reads the provider secret")
	unset.RunE = func(cmd *cobra.Command, _ []string) error {
		for _, p := range []string{settingsFile, secretFile} {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Removed. Now restart the agent: sudo systemctl restart zyphron-agent")
		return nil
	}
	cmd.AddCommand(set, unset)
	return cmd
}

// cloudflareFrom is the Cloudflare client for the proxy switch, when the DNS
// settings name Cloudflare (nil otherwise: the switch then says how to set it).
func cloudflareFrom(p dnsPaths) (api.Proxier, error) {
	s, tok, err := loadDNS(p)
	if err != nil || s == nil || s.Provider.Name != "cloudflare" {
		return nil, err
	}
	return cloudflare.Client{Token: tok}, nil
}
