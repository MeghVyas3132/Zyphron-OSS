package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
)

// defaultEnvFile holds the install's settings; the agent and server units
// both read it.
const defaultEnvFile = "/etc/zyphron/zyphron.env"

// installSettings turns `server init`'s choices into the env file's keys.
// An empty value removes the key. The quick start names projects
// <project>.<ip-with-dashes>.sslip.io, so it needs the public IP and no
// base domain.
func installSettings(profile, baseDomain string, quickStart bool, publicIP string) (map[string]string, error) {
	if profile != agent.ProfileLite && profile != agent.ProfileFull {
		return nil, fmt.Errorf("--profile %q: want lite or full", profile)
	}
	kv := map[string]string{"ZYPHRON_PROFILE": profile}
	if publicIP != "" {
		b, err := baseFrom("", false, publicIP) // the same check the server makes
		if err != nil {
			return nil, err
		}
		ips := make([]string, 0, 2)
		for _, ip := range b.PublicIPs() {
			ips = append(ips, ip.String())
		}
		kv["ZYPHRON_PUBLIC_IP"] = strings.Join(ips, ",")
	}
	switch {
	case quickStart && baseDomain != "":
		return nil, errors.New("give either --base-domain or --quick-start")
	case quickStart:
		if publicIP == "" {
			return nil, errors.New("--quick-start needs --public-ip (projects answer at <project>.<ip>.sslip.io)")
		}
		kv["ZYPHRON_DOMAIN"] = ""
	case baseDomain != "":
		d := strings.ToLower(strings.TrimSuffix(baseDomain, "."))
		if !validDomain(d) {
			return nil, fmt.Errorf("--base-domain %q is not a domain name", baseDomain)
		}
		kv["ZYPHRON_DOMAIN"] = d
	}
	return kv, nil
}

func validDomain(d string) bool {
	labels := strings.Split(d, ".")
	if len(labels) < 2 || len(d) > 253 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, r := range l {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return false
			}
		}
	}
	return true
}

// setEnvFile sets keys in a KEY=value file (systemd EnvironmentFile), keeping
// every other line; an empty value removes the key. The file is mode 0600.
func setEnvFile(path string, kv map[string]string) error {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var out []string
	done := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(string(old), "\n"), "\n") {
		if line == "" && len(old) == 0 {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		if v, set := kv[strings.TrimSpace(key)]; ok && set {
			done[strings.TrimSpace(key)] = true
			if v != "" {
				out = append(out, key+"="+v)
			}
			continue
		}
		out = append(out, line)
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !done[k] && kv[k] != "" {
			out = append(out, k+"="+kv[k])
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(out, "\n")+"\n"), 0o600); err != nil { //nolint:gosec // an owner-given path
		return err
	}
	return os.Rename(tmp, path)
}

// readEnvFile reads KEY=VALUE lines (a missing file is empty).
func readEnvFile(path string) (map[string]string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // an owner-given path
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	kv := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && !strings.HasPrefix(k, "#") {
			kv[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return kv, nil
}
