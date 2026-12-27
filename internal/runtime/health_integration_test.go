//go:build integration

package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// A container that crashed once and has run since is healthy again: its
// restart count never goes back to zero on its own.
func TestCrashedOnceRecovers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Pull(ctx, "alpine:3.22"); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, plan.Container{Service: "crash", Name: "zy-crash-" + time.Now().Format("150405.000"), Image: "alpine:3.22",
		Command: []string{"sh", "-c", "[ -e /ran ] && exec sleep 600; touch /ran; exit 1"}, Restart: "unless-stopped", MemoryMB: 32}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	sawUnready := false
	for {
		// The count first: a crash between the two reads must not pair the
		// health from before it with the count from after it.
		res, err := rt.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ok, err := rt.Healthy(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if res.Container.RestartCount > 0 && !ok {
			sawUnready = true
		}
		if ok && res.Container.RestartCount > 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("never healthy again after one crash")
		case <-time.After(500 * time.Millisecond):
		}
	}
	if !sawUnready {
		t.Fatal("counted healthy the moment it restarted")
	}
	lc := func() string {
		res, err := rt.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if res.Container.HostConfig.LogConfig.Type != "json-file" {
			t.Skip("this host's log driver rotates or ships logs itself")
		}
		return res.Container.HostConfig.LogConfig.Config["max-size"]
	}()
	if lc == "" {
		t.Fatal("container logs have no size limit")
	}
}
