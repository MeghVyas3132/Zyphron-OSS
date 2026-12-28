package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	unitName = "zyphron-update.service"
	unitPath = "/etc/systemd/system/" + unitName
)

// The update runs in a service of its own, from a copy of the version that
// works. It is enabled while it runs, so that after a power cut the machine
// comes back and finishes it, whatever state the installed binary is in.
const unit = `[Unit]
Description=Zyphron update (removes itself when done)
After=network-online.target docker.service
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=exec
EnvironmentFile=-/etc/zyphron/zyphron.env
ExecStart=%s update-host run --dir %s
Restart=on-failure
RestartSec=10

[Install]
WantedBy=multi-user.target
`

func updaterIn(dir string) string { return filepath.Join(dir, "updater") }

// Launch hands b to the updater. The agent may not write to the system's
// directories, so systemd starts a process that may.
func Launch(ctx context.Context, dir string, b Build) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	req, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if err := copyExec("/proc/self/exe", updaterIn(dir)); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(dir, "request.json"), req, 0o600); err != nil {
		return err
	}
	return begin(ctx, dir)
}

// Revive starts the updater again when an update is unfinished and nobody is
// at it. Its service does that by itself; this is for when that is gone.
func Revive(ctx context.Context, dir string) error {
	out, _ := exec.CommandContext(ctx, "systemctl", "is-active", unitName).Output()
	if st := strings.TrimSpace(string(out)); st == "active" || st == "activating" {
		return nil
	}
	if err := exec.CommandContext(ctx, updaterIn(dir), "version").Run(); err != nil { //nolint:gosec // our own copy
		if err := copyExec("/proc/self/exe", updaterIn(dir)); err != nil {
			return err
		}
	}
	return begin(ctx, dir)
}

func begin(ctx context.Context, dir string) error {
	out, err := exec.CommandContext(ctx, "systemd-run", "--quiet", "--collect", "--wait", "--unit=zyphron-update-start", //nolint:gosec // fixed arguments
		updaterIn(dir), "update-host", "start", "--dir", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func systemctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

// StartUnit installs the update's service and starts it.
func StartUnit(ctx context.Context, dir string) error {
	if strings.ContainsAny(dir, " \t\n%\"'\\") || !filepath.IsAbs(dir) {
		return fmt.Errorf("--dir %q", dir)
	}
	if err := writeFile(unitPath, fmt.Appendf(nil, unit, updaterIn(dir), dir), 0o644); err != nil {
		return err
	}
	if err := systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := systemctl(ctx, "enable", "--quiet", unitName); err != nil {
		return err
	}
	wants := filepath.Join(filepath.Dir(unitPath), "multi-user.target.wants")
	if err := errors.Join(syncDir(wants), syncDir(filepath.Dir(unitPath))); err != nil {
		return err
	}
	return systemctl(ctx, "start", "--no-block", unitName)
}

// RemoveUnit takes the service and the updater away again.
func RemoveUnit(ctx context.Context, dir string) error {
	_ = systemctl(ctx, "disable", "--quiet", unitName)
	for _, p := range []string{unitPath, filepath.Join(dir, "request.json"), updaterIn(dir)} {
		_ = os.Remove(p) //nolint:gosec // fixed names in the updater's own directory
	}
	return systemctl(ctx, "daemon-reload")
}

// ForgetRequest takes back what the agent asked for, once it is done.
func ForgetRequest(dir string) error {
	if err := os.Remove(filepath.Join(dir, "request.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncDir(dir)
}

// Request is the build the agent asked for, or an empty one: also when it is
// unreadable, which must not keep an unfinished update from ending.
func Request(dir string) (Build, error) {
	var b Build
	raw, err := os.ReadFile(filepath.Join(dir, "request.json"))
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	if json.Unmarshal(raw, &b) != nil {
		return Build{}, nil
	}
	return b, nil
}
