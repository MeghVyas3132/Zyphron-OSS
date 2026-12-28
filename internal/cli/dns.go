package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
)

const (
	defaultDNSSettings = "/etc/zyphron/dns.json"
	defaultDNSSecret   = "/etc/zyphron/secrets/dns-token" //nolint:gosec // a path, not a credential
	caddyComponent     = "zyphron-caddy"
)

func newDNSCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "dns", Short: "Wildcard certificates for the base domain through your DNS provider"}
	var domain, tokenFile, settingsFile, secretFile, keyFile string
	var settings []string
	set := &cobra.Command{
		Use:   "set <provider>",
		Short: "Get one wildcard certificate for the base domain by DNS-01 (run on the server host)",
		Long: `Get one certificate for <domain> and *.<domain> by the ACME DNS-01 challenge,
through your DNS provider's API, instead of one per name. The token needs
permission to edit the zone's DNS records (Cloudflare: Zone.DNS edit, for
that zone only). Providers: ` + strings.Join(proxy.Providers(), ", ") + `.
The token is sealed with the master key (like every stored credential). The
agent uses it within a minute; nothing restarts. Cloudflare is easier to connect
in the dashboard or with ` + "`zyphron cloudflare connect`" + `, which also makes the
DNS record; what is connected there wins over this.`,
		Args: cobra.ExactArgs(1),
	}
	f := set.Flags()
	f.StringVar(&domain, "domain", "", "the base domain (required)")
	f.StringVar(&tokenFile, "token-file", "", "file holding the provider's API token or secret key (required)")
	f.StringArrayVar(&settings, "setting", nil, "provider setting KEY=VALUE, e.g. region=eu-west-1 for route53 (repeatable)")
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
		paths := dnsconf.Paths{Settings: settingsFile, Secret: secretFile, Key: keyFile}
		if err := paths.Save(dnsconf.Settings{Domain: domain, Provider: p}, string(tok)); err != nil {
			return fmt.Errorf("%w (without a master key, run `zyphron server init` first)", err)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Saved. Within a minute the agent has Caddy get one certificate for %s and *.%s.\n", domain, domain)
		return nil
	}
	unset := &cobra.Command{Use: "unset", Short: "Go back to one certificate per name", Args: cobra.NoArgs}
	unset.Flags().StringVar(&settingsFile, "settings-file", defaultDNSSettings, "where the agent reads DNS settings")
	unset.Flags().StringVar(&secretFile, "secret-file", defaultDNSSecret, "where the agent reads the provider secret")
	unset.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := (dnsconf.Paths{Settings: settingsFile, Secret: secretFile}).Remove(); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Removed. Within a minute the agent goes back to one certificate per name.")
		return nil
	}
	cmd.AddCommand(set, unset)
	return cmd
}
