//go:build integration

package runtime

import (
	"context"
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
	if hc.NanoCPUs != 500_000_000 || hc.Memory != 32<<20 {
		t.Fatalf("limits: %d nano CPUs, %d bytes", hc.NanoCPUs, hc.Memory)
	}
}

// An OOM kill of a Zyphron container reaches the agent, named by its service.
func TestOOMKillSeen(t *testing.T) {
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
	time.Sleep(time.Second) // let the event stream connect
	svc := "oom-it-" + time.Now().Format("150405")
	id, err := rt.Create(ctx, plan.Container{Service: svc, Name: "zyphron-" + svc, Image: image,
		Command: []string{"sh", "-c", "tail /dev/zero"}, MemoryMB: 16}, // grows until the kernel kills it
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
			t.Fatal("no OOM kill seen")
		}
	}
}
