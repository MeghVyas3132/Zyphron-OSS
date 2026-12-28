//go:build integration

package runtime

import (
	"fmt"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

// A crash is what Docker's restart policy answers; a frozen process still runs.
func TestCrashAndFreeze(t *testing.T) {
	d, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	name := fmt.Sprintf("zyphron-crash-test-%d", time.Now().UnixNano())
	if out, err := exec.Command("docker", "run", "-d", "--name", name, "--restart", "unless-stopped", "alpine:3.22", "sleep", "600").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	look := func(format string) string {
		out, _ := exec.Command("docker", "inspect", "-f", format, name).Output()
		return string(out)
	}
	if err := d.Signal(t.Context(), name, "STOP"); err != nil || look("{{.State.Running}}") != "true\n" {
		t.Fatalf("frozen: %v, %s", err, look("{{.State.Status}}"))
	}
	if err := d.Signal(t.Context(), name, "CONT"); err != nil {
		t.Fatal(err)
	}
	first := look("{{.State.StartedAt}}")
	if err := d.Signal(t.Context(), name, "KILL"); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if look("{{.State.Running}}") == "true\n" && look("{{.State.StartedAt}}") != first {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Killing a process of this machine takes root; without, it is a docker
	// kill, which Docker takes for the owner's wish.
	if runtime.GOOS == "linux" && exec.Command("sh", "-c", `test "$(id -u)" = 0`).Run() == nil {
		t.Fatal("Docker did not start it again")
	}
	if look("{{.State.Running}}") == "true\n" {
		t.Fatal("it did not end")
	}
}
