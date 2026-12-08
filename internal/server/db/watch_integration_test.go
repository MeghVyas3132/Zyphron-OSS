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
	if prev, err := d.SwapWatchHeartbeat(ctx, []byte(`{"probes":[]}`)); err != nil || prev != nil {
		t.Fatalf("first heartbeat: %q %v", prev, err)
	}
	if prev, err := d.SwapWatchHeartbeat(ctx, []byte(`{"probes":[{"url":"https://a/","ok":true,"ms":1}]}`)); err != nil ||
		string(prev) != `{"probes": []}` {
		t.Fatalf("second heartbeat: %q %v", prev, err)
	}
	for name, f := range map[string]func(context.Context) (time.Time, bool, error){"agent": d.AgentLastSeen, "watch": d.WatchLastSeen} {
		at, ever, err := f(ctx)
		if err != nil || !ever || time.Since(at) > time.Minute {
			t.Fatalf("%s: %v %v %v", name, at, ever, err)
		}
	}
}

func TestWatchToken(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	tok, err := d.CreateToken(ctx, KindWatch)
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]bool{KindWatch: true, KindAgent: false, KindOwner: false} {
		if ok, err := d.CheckToken(ctx, tok, kind); err != nil || ok != want {
			t.Fatalf("%s: %v %v", kind, ok, err)
		}
	}
}
