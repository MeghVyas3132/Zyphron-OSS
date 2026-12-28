//go:build integration

package runtime

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestDockerLogs(t *testing.T) {
	d, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	for _, tty := range []bool{false, true} {
		name := fmt.Sprintf("zyphron-logs-test-%v-%d", tty, time.Now().UnixNano())
		args := []string{"run", "--name", name, fmt.Sprintf("--tty=%v", tty), "alpine:3.22", "sh", "-c", "for i in 1 2 3 4 5; do echo line $i; done; echo oops >&2"}
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
		var got []string
		if err := d.Logs(t.Context(), name, time.Now().Add(-time.Hour), 100, func(at time.Time, stderr bool, text []byte) {
			if time.Since(at) > time.Minute {
				t.Errorf("at %s", at)
			}
			got = append(got, fmt.Sprintf("%s %v", text, stderr))
		}); err != nil {
			t.Fatal(err)
		}
		all := strings.Join(got, ",")
		if len(got) != 6 || !strings.Contains(all, "line 5 false") || !strings.Contains(all, fmt.Sprintf("oops %v", !tty)) {
			t.Errorf("tty %v: %v", tty, got)
		}
		// Docker promises no order between the two streams, only how many.
		n := 0
		if err := d.Logs(t.Context(), name, time.Now().Add(-time.Hour), 3, func(time.Time, bool, []byte) { n++ }); err != nil || n != 3 {
			t.Errorf("tty %v: the last three are %d, %v", tty, n, err)
		}
		if err := d.Logs(t.Context(), name, time.Now(), 10, func(time.Time, bool, []byte) { t.Error("a line from the future") }); err != nil {
			t.Fatal(err)
		}
	}
}
