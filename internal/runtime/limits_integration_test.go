//go:build integration

package runtime

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestCPULimitApplied(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const image = "alpine:3.22"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, plan.Container{Service: "cpu", Name: "zyphron-it-cpu-" + time.Now().Format("150405"), Image: image,
		Command: []string{"sleep", "60"}, MemoryMB: 32, CPUs: 0.5}, map[string]string{LabelManaged: "true", LabelService: "cpu"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	res, err := rt.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	hc := res.Container.HostConfig
	// No swap beyond the limit: a memory limit is the limit (and the OOM rule
	// sees a kill, not a crawl through swap).
	if hc.NanoCPUs != 500_000_000 || hc.Memory != 32<<20 || hc.MemorySwap != hc.Memory {
		t.Fatalf("limits: %d nano CPUs, %d bytes, %d with swap", hc.NanoCPUs, hc.Memory, hc.MemorySwap)
	}
}

// An OOM kill of a Zyphron container reaches the agent, named by its service,
// whether Docker reports it as an oom event or (as it sometimes does on cgroup
// v2) only as a die with exit 137.
func TestOOMKillSeen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const image = "alpine:3.22"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	kills := rt.OOMKills(ctx)
	time.Sleep(time.Second) // let the event stream connect
	svc := "oom-it-" + time.Now().Format("150405")
	id, err := rt.Create(ctx, plan.Container{Service: svc, Name: "zyphron-" + svc, Image: image,
		Command: []string{"tail", "/dev/zero"}, MemoryMB: 16}, // grows until the kernel kills it
		map[string]string{LabelManaged: "true", LabelService: svc})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	n := 0
	deadline := time.After(time.Minute)
	for {
		select {
		case k := <-kills:
			if k.Service != svc {
				continue
			}
			if time.Since(k.At) > time.Minute {
				t.Fatalf("kill time %v", k.At)
			}
			n++
			deadline = time.After(5 * time.Second) // then watch for a duplicate
		case <-deadline:
			if n != 1 {
				out, _ := exec.Command("docker", "inspect", "--format", "{{json .State}}", id).CombinedOutput()
				t.Fatalf("%d OOM kills reported, want 1; container state: %s", n, out)
			}
			// Removing it (SIGKILL from Docker) is not an OOM kill.
			if err := rt.Remove(ctx, id); err != nil {
				t.Fatal(err)
			}
			select {
			case k := <-kills:
				if k.Service == svc {
					t.Fatal("a removal counted as an OOM kill")
				}
			case <-time.After(3 * time.Second):
			}
			return
		}
	}
}

// Stopping a container (Docker's SIGKILL after the grace period) is not an
// OOM kill.
func TestStopIsNotAnOOMKill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const image = "alpine:3.22"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	kills := rt.OOMKills(ctx)
	time.Sleep(time.Second)
	svc := "stop-it-" + time.Now().Format("150405")
	// sh as PID 1 ignores SIGTERM, so the stop ends in SIGKILL and exit 137.
	id, err := rt.Create(ctx, plan.Container{Service: svc, Name: "zyphron-" + svc, Image: image,
		Command: []string{"sh", "-c", "trap '' TERM; while true; do sleep 1; done"}, MemoryMB: 32},
		map[string]string{LabelManaged: "true", LabelService: svc})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := rt.Stop(ctx, id, time.Second); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command("docker", "inspect", "--format", "{{.State.ExitCode}}", id).CombinedOutput()
	if strings.TrimSpace(string(out)) != "137" {
		t.Fatalf("exit code %s, want 137 (the test needs a SIGKILL)", out)
	}
	select {
	case k := <-kills:
		if k.Service == svc {
			t.Fatal("a stop counted as an OOM kill")
		}
	case <-time.After(3 * time.Second):
	}
}
