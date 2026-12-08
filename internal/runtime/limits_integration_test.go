//go:build integration

package runtime

import (
	"context"
	"fmt"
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
// Docker on cgroup v2 sometimes reports a real OOM kill as a plain exit 137
// (OOMKilled false, no oom event; seen on GitHub's Ubuntu 24.04 runners), so
// the test tries up to three containers and fails only when none is reported.
func TestOOMKillSeen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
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
	var states []string
	for try := 0; try < 3; try++ {
		svc := fmt.Sprintf("oom-it-%s-%d", time.Now().Format("150405"), try)
		id, err := rt.Create(ctx, plan.Container{Service: svc, Name: "zyphron-" + svc, Image: image,
			Command: []string{"sh", "-c", "sleep 2; tail /dev/zero"}, MemoryMB: 16}, // grows until the kernel kills it
			map[string]string{LabelManaged: "true", LabelService: svc})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
		if err := rt.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
		wait := time.After(45 * time.Second)
	watch:
		for {
			select {
			case k := <-kills:
				if k.Service == svc {
					if time.Since(k.At) > time.Minute {
						t.Fatalf("kill time %v", k.At)
					}
					return
				}
			case <-wait:
				out, _ := exec.Command("docker", "inspect", "--format", "{{json .State}}", id).CombinedOutput()
				states = append(states, string(out))
				break watch
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	t.Fatalf("no OOM kill reported in three tries; container states: %v", states)
}
