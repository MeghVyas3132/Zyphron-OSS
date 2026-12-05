//go:build integration

package db

import (
	"context"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestLastSeen(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if _, ever, err := d.AgentLastSeen(ctx); err != nil || ever {
		t.Fatalf("fresh agent: %v %v", ever, err)
	}
	if _, ever, err := d.WatchLastSeen(ctx); err != nil || ever {
		t.Fatalf("fresh watcher: %v %v", ever, err)
	}
	if err := d.RecordAgentStatus(ctx, plan.Status{Revision: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordWatchHeartbeat(ctx, []byte(`{"probes":[]}`)); err != nil {
		t.Fatal(err)
	}
	for name, f := range map[string]func(context.Context) (time.Time, bool, error){"agent": d.AgentLastSeen, "watch": d.WatchLastSeen} {
		at, ever, err := f(ctx)
		if err != nil || !ever || time.Since(at) > time.Minute {
			t.Fatalf("%s: %v %v %v", name, at, ever, err)
		}
	}
}
