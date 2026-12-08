package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/upgrade"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
)

func newAgentUpgradeCmd() *cobra.Command {
	var ver, server, tokenFile, binary, envFile string
	var requireSig, allowDowngrade bool
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Install a release of zyphron on this host and restart the agent (containers keep running)",
		Long: `Download a release, check it against checksums.txt (and the checksum file's
cosign signature when cosign is installed), keep the current binary as
zyphron.prev and restart the agent. Containers and Caddy keep running.
Without --version it installs the version the server runs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if ver == "" {
				v, err := serverVersion(cmd.Context(), server, tokenFile)
				if err != nil {
					return fmt.Errorf("which version? the server did not say (%w): give --version vX.Y.Z", err)
				}
				ver = v
			}
			if ver == "dev" {
				return errors.New("the server is a development build: give --version vX.Y.Z")
			}
			set, err := upgradeSettings(envFile, requireSig)
			if err != nil {
				return err
			}
			u := &upgrade.Upgrader{BaseURL: set.releaseURL, Binary: binary, RequireSignature: set.requireSig,
				Current: version.Version, AllowDowngrade: allowDowngrade,
				Restart: func(ctx context.Context) error {
					out, err := exec.CommandContext(ctx, "systemctl", "restart", "zyphron-agent").CombinedOutput()
					if err != nil {
						return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
					}
					return nil
				}}
			if path, err := exec.LookPath("cosign"); err == nil {
				u.Verify = cosignVerify(path)
			}
			if err := u.Run(cmd.Context(), ver); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "zyphron %s installed at %s (previous: %s.prev); the agent restarted\n", ver, binary, binary)
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&ver, "version", "", "release to install, e.g. v0.2.0 (default: the server's)")
	f.StringVar(&server, "server", "http://127.0.0.1:7800", "server URL")
	f.StringVar(&tokenFile, "token-file", "/etc/zyphron/agent.token", "agent token, to ask the server its version")
	f.StringVar(&envFile, "env-file", defaultEnvFile, "the install's settings: ZYPHRON_RELEASE_URL and ZYPHRON_REQUIRE_SIGNATURE, set by install.sh")
	f.StringVar(&binary, "binary", "/usr/local/bin/zyphron", "the installed binary to replace")
	f.BoolVar(&requireSig, "require-signature", false, "refuse a release whose checksums are not signed and verified by cosign (installs made with install.sh --require-signature always do)")
	f.BoolVar(&allowDowngrade, "allow-downgrade", false, "install a release older than this binary")
	return cmd
}

type upgradeFrom struct {
	releaseURL string
	requireSig bool
}

// upgradeSettings are where releases come from and whether they must be
// signed: fixed at install in the settings file (root-owned), not taken from
// the caller's environment, and a flag can only add the signature requirement.
func upgradeSettings(envFile string, requireSig bool) (upgradeFrom, error) {
	kv, err := readEnvFile(envFile)
	if err != nil {
		return upgradeFrom{}, err
	}
	s := upgradeFrom{releaseURL: upgrade.DefaultBaseURL, requireSig: requireSig || kv["ZYPHRON_REQUIRE_SIGNATURE"] == "1"}
	if u := kv["ZYPHRON_RELEASE_URL"]; u != "" {
		s.releaseURL = u
	}
	return s, nil
}

func serverVersion(ctx context.Context, server, tokenFile string) (string, error) {
	tok, err := os.ReadFile(tokenFile) //nolint:gosec // an owner-given path
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(server, "/")+"/v1/version", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("server: %s", resp.Status)
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", err
	}
	return v.Version, nil
}

// cosignVerify checks the keyless signature GitHub Actions made on a release's
// checksums.txt.
func cosignVerify(cosign string) func(ctx context.Context, sums, bundle []byte) error {
	return func(ctx context.Context, sums, bundle []byte) error {
		dir, err := os.MkdirTemp("", "zyphron-verify-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		s, b := dir+"/checksums.txt", dir+"/checksums.txt.sigstore.json"
		if err := errors.Join(os.WriteFile(s, sums, 0o600), os.WriteFile(b, bundle, 0o600)); err != nil {
			return err
		}
		out, err := exec.CommandContext(ctx, cosign, "verify-blob", "--bundle", b, s, //nolint:gosec // cosign from PATH, fixed arguments
			// Only the release workflow, run for a v* tag, signs releases.
			"--certificate-identity-regexp", `^https://github\.com/MeghVyas3132/Zyphron-OSS/\.github/workflows/release\.yml@refs/tags/v`,
			"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com").CombinedOutput()
		if err != nil {
			return fmt.Errorf("cosign: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}
