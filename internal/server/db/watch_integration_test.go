//go:build integration

package db

import (
	"context"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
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
	var prev []byte
	beat := func(body string, evs ...release.Event) ([]release.Event, error) {
		return d.SwapWatchHeartbeat(ctx, []byte(body), func(p []byte) []release.Event { prev = p; return evs })
	}
	if _, err := beat(`{"probes":[]}`); err != nil || prev != nil {
		t.Fatalf("first heartbeat: %q %v", prev, err)
	}
	down := release.Event{ID: "site-1", Kind: "incident.site_down", Subject: "https://a/", At: time.Now()}
	if fresh, err := beat(`{"probes":[{"url":"https://a/","ok":true,"ms":1}]}`, down); err != nil || len(fresh) != 1 || string(prev) != `{"probes": []}` {
		t.Fatalf("second heartbeat: %q %v %v", prev, fresh, err)
	}
	if fresh, err := beat(`{"probes":[]}`, down); err != nil || len(fresh) != 0 {
		t.Fatalf("the same event again: %v %v", fresh, err)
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
