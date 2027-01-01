//go:build integration

package agent

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A power cut or a full disk can leave half of the configuration Caddy saved,
// or none of it. Caddy must come back with the agent's socket anyway, and keep
// a configuration that is whole. This runs the command as it ships.
func TestCaddyStartsFromADamagedSavedConfiguration(t *testing.T) {
	p, err := LoadSystem("../../deploy/system.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var image string
	var command []string
	for _, c := range p.Containers {
		if c.Service == "zyphron-caddy" {
			image, command = c.Image, c.Command
		}
	}
	if len(command) != 3 {
		t.Fatalf("command = %q, want sh -c script", command)
	}
	whole := `{"admin":{"listen":"unix//run/zyphron/caddy/admin.sock"},"apps":{"http":{"servers":{"a":{"listen":[":8080"],"routes":[{"handle":[{"handler":"static_response","body":"kept"}]}]}}}}}`
	for name, tc := range map[string]struct {
		saved string
		kept  bool
	}{
		"whole": {whole, true},
		"half":  {whole[:len(whole)-20], false},
		"empty": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			box := "zy-it-caddy-saved-" + name + "-" + time.Now().Format("150405")
			t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", box).Run() })                                                          //nolint:gosec // a name made here
			out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--name", box, "-e", "SAVED="+tc.saved, "--entrypoint", "sh", image, "-c", //nolint:gosec // the shipped command
				`mkdir -p /config/caddy; printf %s "$SAVED" > /config/caddy/autosave.json; `+command[2]).CombinedOutput()
			if err != nil {
				t.Fatalf("start: %v %s", err, out)
			}
			check := "test -S /run/zyphron/caddy/admin.sock && test -e /config/caddy/autosave.json.bad"
			if tc.kept {
				check = "wget -qO- http://127.0.0.1:8080/ | grep -q kept && test ! -e /config/caddy/autosave.json.bad"
			}
			for {
				if exec.CommandContext(ctx, "docker", "exec", box, "sh", "-c", check).Run() == nil { //nolint:gosec // as above
					return
				}
				if up, _ := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.State.Running}}", box).Output(); strings.TrimSpace(string(up)) != "true" { //nolint:gosec // as above
					logs, _ := exec.Command("docker", "logs", box).CombinedOutput() //nolint:gosec // as above
					t.Fatalf("Caddy did not come back: %s", logs)
				}
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
}
