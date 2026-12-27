//go:build integration

package runtime

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// A job cancelled at any moment, including while Docker is still creating
// its container, leaves no container behind.
func TestCancelledJobLeavesNoContainer(t *testing.T) {
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := rt.Pull(ctx, "alpine:3.22"); err != nil {
		t.Fatal(err)
	}
	mark := fmt.Sprintf("cancel-%d", time.Now().UnixNano())
	for i := range 30 {
		jctx, cancel := context.WithTimeout(ctx, time.Duration(i)*3*time.Millisecond)
		_, _ = rt.RunJob(jctx, Job{Image: "alpine:3.22", Cmd: []string{"sleep", "300"}, Labels: map[string]string{"zy-it": mark}},
			nil, io.Discard, io.Discard)
		cancel()
	}
	obs, err := rt.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	left := 0
	for _, o := range obs {
		if o.Labels["zy-it"] == mark {
			left++
			_ = rt.Remove(ctx, o.ID)
		}
	}
	if left > 0 {
		t.Fatalf("%d of 30 cancelled jobs left a container", left)
	}
}

// A job joins its further networks before it starts: it reaches a container
// that is only on one of them, by name.
func TestJobJoinsFurtherNetworks(t *testing.T) {
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := rt.Pull(ctx, "alpine:3.22"); err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	first, second, peer := "zy-it-jobnet-a-"+suffix, "zy-it-jobnet-b-"+suffix, "zy-it-jobpeer-"+suffix
	for _, n := range []string{first, second} {
		if err := rt.EnsureNetwork(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	id, err := rt.Create(ctx, plan.Container{Service: "peer", Name: peer, Image: "alpine:3.22", Command: []string{"sleep", "120"},
		Networks: []string{second}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = rt.Remove(context.Background(), id)
		_ = rt.RemoveNetwork(context.Background(), first)
		_ = rt.RemoveNetwork(context.Background(), second)
	})
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	code, err := rt.RunJob(ctx, Job{Image: "alpine:3.22", Cmd: []string{"getent", "hosts", peer}, Network: first, Networks: []string{second}},
		nil, &out, &out)
	if err != nil || code != 0 {
		t.Fatalf("job did not reach %s on its second network: code %d, %v, %s", peer, code, err, out.String())
	}
}

// The agent names a component's container with a suffix that changes with its
// settings; backups name the component ("zyphron-postgres").
func TestExecFindsAComponentByItsService(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	service := "zy-comp-" + time.Now().Format("150405")
	rt.Scope = service
	if err := rt.Pull(ctx, "alpine:3.22"); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, plan.Container{Service: service, Name: service + "-ab12cd34", Image: "alpine:3.22", Command: []string{"sleep", "60"}},
		map[string]string{LabelSystem: "true", LabelService: service})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if code, err := rt.Exec(ctx, service, []string{"echo", "found"}, nil, &out, nil); err != nil || code != 0 || out.String() != "found\n" {
		t.Fatalf("%d %v %q", code, err, out.String())
	}
	if _, err := rt.Exec(ctx, service+"-nope", []string{"true"}, nil, nil, nil); err == nil || !strings.Contains(err.Error(), service+"-nope") {
		t.Fatalf("a container that does not exist: %v", err)
	}
}
