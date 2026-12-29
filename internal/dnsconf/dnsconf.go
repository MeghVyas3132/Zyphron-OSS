// Package dnsconf keeps the node's DNS provider settings: which provider gets
// the wildcard certificate of the base domain, and its secret. They come from
// `zyphron dns set` on the host or from the server (Cloudflare connected in the
// dashboard), and are kept on disk so a restart needs neither.
package dnsconf

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
)

// Settings say which provider answers for Domain. Rev is the server's revision
// of them, "" for settings made on the host.
type Settings struct {
	Domain   string            `json:"domain"`
	Provider proxy.DNSProvider `json:"provider"`
	Rev      string            `json:"rev,omitempty"`
}

// Secret is what the server hands its agent: the settings with their secret.
type Secret struct {
	Settings
	Secret string `json:"secret"`
}

// Paths is where the settings, the sealed secret and the key that opens it are.
type Paths struct{ Settings, Secret, Key string }

// Load returns the settings and the secret, or nil when there are none.
func (p Paths) Load() (*Settings, string, error) {
	b, err := os.ReadFile(p.Settings)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var s Settings
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, "", fmt.Errorf("%s: %w", p.Settings, err)
	}
	if err := s.Provider.Validate(); err != nil {
		return nil, "", fmt.Errorf("%s: %w", p.Settings, err)
	}
	sealed, err := os.ReadFile(p.Secret)
	if err != nil {
		return nil, "", fmt.Errorf("DNS provider secret: %w", err)
	}
	box, err := secret.Load(p.Key)
	if err != nil {
		return nil, "", fmt.Errorf("DNS provider secret: %w", err)
	}
	tok, err := box.Open(sealed)
	if err != nil {
		return nil, "", fmt.Errorf("DNS provider secret %s: %w (sealed with another master key?)", p.Secret, err)
	}
	return &s, string(tok), nil
}

// Save stores the settings, the secret sealed with the master key.
func (p Paths) Save(s Settings, token string) error {
	if s.Domain == "" {
		return errors.New("DNS settings without a domain")
	}
	if err := s.Provider.Validate(); err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return errors.New("the DNS provider secret is empty or spans lines")
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	box, err := secret.Load(p.Key)
	if err != nil {
		return err
	}
	sealed, err := box.Seal([]byte(token))
	if err != nil {
		return err
	}
	// The secret first: settings without their secret would stop the agent.
	for _, f := range []struct {
		path string
		b    []byte
	}{{p.Secret, sealed}, {p.Settings, b}} {
		if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
			return err
		}
		if err := WriteFile(f.path, f.b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Remove forgets the settings and the secret.
func (p Paths) Remove() error {
	for _, f := range []string{p.Settings, p.Secret} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Keeper hands Caddy the provider's secret in a file only root can read, in a
// directory mounted into Caddy at the same path. Caddy's configuration names the
// file, so a new secret is a reload, never a restart, and the secret is in
// neither the plan nor the configuration. The directory survives a reboot:
// Caddy starts on its last configuration before the agent runs.
type Keeper struct {
	Paths
	Dir string
	// Refused is why the settings cannot be used (a Caddy without Dir mounted);
	// "" when they can.
	Refused string

	loaded bool
	last   *proxy.Wildcard
	stamp  string
}

const filePrefix = "dns-"

// Sync brings the settings in line with want, the plan's (nil: the server has
// none, so the host's own count), and returns the wildcard Caddy should serve.
// fetch asks the server for the secret. On an error the wildcard in use stays.
func (k *Keeper) Sync(ctx context.Context, want *plan.DNS, fetch func(context.Context) (Secret, error)) (w *proxy.Wildcard, changed bool, err error) {
	if want != nil {
		if err := k.follow(ctx, *want, fetch); err != nil {
			if k.loaded {
				return k.last, false, err
			}
			// After a restart, what the host has is better than nothing.
			w, changed, _ := k.Sync(ctx, nil, nil)
			return w, changed, err
		}
	}
	stamp := k.filesStamp()
	if k.loaded && stamp == k.stamp {
		return k.last, false, nil
	}
	s, tok, err := k.Load()
	if err != nil {
		return k.last, false, err
	}
	var next *proxy.Wildcard
	keep := ""
	if s != nil {
		if k.Refused != "" {
			return k.last, false, errors.New(k.Refused)
		}
		sum := sha256.Sum256([]byte(tok))
		keep = filePrefix + hex.EncodeToString(sum[:8])
		if err := os.MkdirAll(k.Dir, 0o700); err != nil {
			return k.last, false, err
		}
		file := filepath.Join(k.Dir, keep)
		if err := WriteFile(file, []byte(tok), 0o600); err != nil {
			return k.last, false, err
		}
		next = &proxy.Wildcard{Domain: s.Domain, DNS: s.Provider, SecretFile: file}
	}
	k.last, k.stamp, k.loaded = next, stamp, true
	return next, true, nil
}

// Clean removes secrets Caddy no longer uses; call it once Caddy has loaded a
// configuration without them.
func (k *Keeper) Clean() error {
	keep := ""
	if k.last != nil {
		keep = filepath.Base(k.last.SecretFile)
	}
	old, err := filepath.Glob(filepath.Join(k.Dir, filePrefix+"*"))
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range old {
		if filepath.Base(f) != keep {
			errs = append(errs, os.Remove(f))
		}
	}
	return errors.Join(errs...)
}

func (k *Keeper) follow(ctx context.Context, want plan.DNS, fetch func(context.Context) (Secret, error)) error {
	have, _, err := k.Load()
	if want.Domain == "" { // disconnected on the server
		if have != nil && have.Rev != "" || err != nil {
			return k.Remove()
		}
		return nil // the host's own settings are not the server's to remove
	}
	if err == nil && have != nil && have.Rev == want.Rev && have.Domain == want.Domain {
		return nil
	}
	got, err := fetch(ctx)
	if err != nil {
		return fmt.Errorf("DNS settings from the server: %w", err)
	}
	return k.Save(got.Settings, got.Secret)
}

// filesStamp changes whenever what either file holds does. Their times are not
// enough: two writes can fall in one tick of the disk's clock.
func (k *Keeper) filesStamp() string {
	h := sha256.New()
	for _, f := range []string{k.Settings, k.Secret} {
		b, err := os.ReadFile(f)
		_, _ = fmt.Fprintf(h, "%v/%d;", err == nil, len(b))
		_, _ = h.Write(b)
	}
	return string(h.Sum(nil))
}

// WriteFile writes b to path with mode perm through a rename, so no reader
// sees half a file and an existing file's mode does not carry over.
func WriteFile(path string, b []byte, perm os.FileMode) error {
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
