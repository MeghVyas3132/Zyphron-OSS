//go:build integration

package db

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// What the dashboard lists as open: the newest word on each problem, until it
// is resolved or too old to act on.
func TestOpenProblemsAndFilters(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	n := 0
	add := func(service, kind string, ago time.Duration) {
		t.Helper()
		n++
		if _, err := d.RecordEvents(ctx, []release.Event{{ID: fmt.Sprintf("e%d", n), Service: service, Kind: kind, Message: "m", At: time.Now().Add(-ago)}}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := d.ChangeMark(ctx)
	if err != nil {
		t.Fatal(err)
	}
	add("host", "host.disk_low", 9*24*time.Hour) // still low
	add("host", "host.memory_low", 2*time.Hour)
	add("host", "host.memory_low.resolved", time.Hour)
	add("shop-web", "incident.oom", 48*time.Hour) // it happened, and passed
	add("shop-api", "incident.oom", time.Hour)
	add("shop-db", "incident.stable_unhealthy", time.Hour)
	add("shop-db", "incident.stable_recovered", time.Minute)
	add("shop-web", "release.started", time.Minute)
	if after, _ := d.ChangeMark(ctx); after == before {
		t.Error("new events do not refresh the pages")
	}
	evs, err := d.OpenProblems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range evs {
		got = append(got, e.Service+" "+e.Kind)
	}
	if want := []string{"shop-api incident.oom", "host host.disk_low"}; !slices.Equal(got, want) {
		t.Errorf("open: %v, want %v", got, want)
	}
	if evs, err := d.RecentEvents(ctx, EventFilter{Service: "shop-web", Limit: 10}); err != nil || len(evs) != 2 || evs[0].Kind != "release.started" {
		t.Errorf("a service's events, newest first: %+v %v", evs, err)
	}
	if evs, err := d.RecentEvents(ctx, EventFilter{Kinds: "releases", Limit: 10}); err != nil || len(evs) != 1 {
		t.Errorf("releases: %+v %v", evs, err)
	}
	page, _ := d.RecentEvents(ctx, EventFilter{Limit: 3})
	if older, err := d.RecentEvents(ctx, EventFilter{Before: page[2].Seq, Limit: 10}); err != nil || len(older) != n-3 {
		t.Errorf("the next page: %d %v", len(older), err)
	}
}

func TestPasskeyLinksExpire(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	old, err := d.CreatePasskeyLink(ctx, -time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.PasskeyLinkValid(ctx, old); ok {
		t.Error("an expired link is valid")
	}
	if err := d.AddPasskey(ctx, Passkey{ID: []byte("k"), Name: "k", Credential: []byte("{}")}, old); err == nil {
		t.Error("an expired link added a passkey")
	}
	if keys, _ := d.Passkeys(ctx); len(keys) != 0 {
		t.Errorf("passkeys %v", keys)
	}
}
