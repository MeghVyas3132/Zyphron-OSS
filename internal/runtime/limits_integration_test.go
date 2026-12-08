//go:build integration

package runtime

import (
	"context"
	"os/exec"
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

// An OOM kill of a Zyphron container reaches the agent, named by its service.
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
		// Grows until the kernel kills it, after a pause: on cgroup v2 containerd
		// watches memory.events only once the task runs, and a kill in the first
		// ~100 ms is reported as a plain exit 137 with no oom event.
		Command: []string{"sh", "-c", "sleep 2; tail /dev/zero"}, MemoryMB: 16},
		map[string]string{LabelManaged: "true", LabelService: svc})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case k := <-kills:
			if k.Service == svc {
				if time.Since(k.At) > time.Minute {
					t.Fatalf("kill time %v", k.At)
				}
				return
			}
		case <-ctx.Done():
			out, _ := exec.Command("docker", "inspect", "--format", "{{json .State}}", id).CombinedOutput()
			t.Fatalf("no OOM kill seen; container state: %s", out)
		}
	}
}
