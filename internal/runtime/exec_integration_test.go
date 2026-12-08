//go:build integration

package runtime

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"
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
