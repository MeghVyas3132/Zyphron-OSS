//go:build integration

package runtime

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// A container Zyphron did not create can be inspected, connected to a
// network and given limits and a restart policy, all without a restart.
func TestAdoptLiveChanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Pull(ctx, "alpine:3.22"); err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405")
	name, netName := "zy-it-legacy-"+suffix, "zy-it-adopt-"+suffix
	id, err := rt.Create(ctx, plan.Container{Service: "legacy", Name: name, Image: "alpine:3.22", Command: []string{"sleep", "300"},
		Env: map[string]string{"B": "2", "A": "1"}, Volumes: []plan.Mount{{Source: "zy-it-adopt-data-" + suffix, Target: "/data"}}},
		map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": "db"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = rt.Remove(context.Background(), id)
		_ = rt.RemoveNetwork(context.Background(), netName)
		_, _ = rt.cli.VolumeRemove(context.Background(), "zy-it-adopt-data-"+suffix, client.VolumeRemoveOptions{})
	})
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	before, err := rt.Inspect(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if before.ID != id || before.Name != name || !before.Running || before.ImageID == "" ||
		!slices.Contains(before.Env, "A=1") || len(before.Mounts) != 1 || before.Labels["com.docker.compose.service"] != "db" {
		t.Fatalf("inspected %+v", before)
	}

	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	if err := rt.Connect(ctx, netName, id); err != nil {
		t.Fatal(err)
	}
	if err := rt.Connect(ctx, netName, id); err != nil { // already connected: no error
		t.Fatalf("second connect: %v", err)
	}
	if err := rt.Update(ctx, id, 96, 0.5, "unless-stopped"); err != nil {
		t.Fatal(err)
	}
	after, err := rt.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(after.Networks, netName) || after.MemoryMB != 96 || after.CPUs != 0.5 || after.Restart != "unless-stopped" {
		t.Fatalf("after live changes: %+v", after)
	}
	// Zero limits and no policy keep what the container has.
	if err := rt.Update(ctx, id, 0, 0, ""); err != nil {
		t.Fatal(err)
	}
	if kept, _ := rt.Inspect(ctx, id); kept.MemoryMB != 96 || kept.CPUs != 0.5 || kept.Restart != "unless-stopped" {
		t.Fatalf("a zero update changed the container: %+v", kept)
	}
	if !slices.Equal(before.Command, []string{"sleep", "300"}) {
		t.Fatalf("command %v", before.Command)
	}
	def, err := rt.ImageDefaults(ctx, before.ImageID)
	if err != nil || !slices.Equal(def.Command, []string{"/bin/sh"}) || len(def.Env) == 0 {
		t.Fatalf("image defaults %+v %v", def, err)
	}
	if !after.Started.Equal(before.Started) || !after.Running {
		t.Fatalf("the container was restarted: started %v, then %v", before.Started, after.Started)
	}
}

// The start of a container of somebody else's is seen, Zyphron's own is not.
func TestStartsSeen(t *testing.T) {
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
	starts := rt.Starts(ctx)
	time.Sleep(time.Second) // let the event stream connect
	name := "zy-starts-" + time.Now().Format("150405")
	for n, labels := range map[string]map[string]string{name + "-own": {LabelManaged: "true"}, name: {"com.docker.compose.project": "legacy"}} {
		id, err := rt.Create(ctx, plan.Container{Service: n, Name: n, Image: image, Command: []string{"sleep", "60"}}, labels)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
		if err := rt.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	for {
		select {
		case s := <-starts:
			if s.Name == name+"-own" {
				t.Fatal("a container of Zyphron's own")
			}
			if s.Name == name {
				if s.Labels["com.docker.compose.project"] != "legacy" {
					t.Fatalf("labels %v", s.Labels)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("not seen")
		}
	}
}
