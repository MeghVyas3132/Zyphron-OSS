//go:build integration

package db

import (
	"context"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// Followers page events by seq: a seq a follower has passed must never be
// filled in later by a transaction that committed after a newer one.
func TestEventSeqsCommitInOrder(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	slow, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Rollback(ctx) }()
	if _, err := insertEvents(ctx, slow, []release.Event{{ID: "slow-1", Service: "demo-web", Kind: "x", At: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	fast := make(chan error, 1)
	go func() {
		_, err := d.RecordEvents(ctx, []release.Event{{ID: "fast-1", Service: "demo-web", Kind: "x", At: time.Now()}})
		fast <- err
	}()
	time.Sleep(300 * time.Millisecond)
	seen, err := d.EventsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var last int64
	for _, e := range seen {
		last = max(last, e.Seq)
	}
	if err := slow.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-fast; err != nil {
		t.Fatal(err)
	}
	all, err := d.EventsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		if e.Seq <= last && !contains(seen, e.ID) {
			t.Fatalf("event %s (seq %d) appeared behind a follower already at seq %d", e.ID, e.Seq, last)
		}
	}
	if len(all) != 2 {
		t.Fatalf("events %+v", all)
	}
}

func contains(evs []compile.StoredEvent, id string) bool {
	for _, e := range evs {
		if e.ID == id {
			return true
		}
	}
	return false
}

// A cron job's output can hold a NUL, which Postgres refuses in text. Refusing
// the event would hold up every later one, for ever.
func TestEventWithNULIsStored(t *testing.T) {
	d := open(t)
	fresh, err := d.RecordEvents(context.Background(), []release.Event{
		{ID: "nul-1", Service: "demo-web", Kind: "cron.failed", Subject: "a\x00b", Message: "out\x00put", At: time.Now()},
		{ID: "nul-2", Service: "demo-web", Kind: "promoted", At: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh) != 2 || fresh[0].Message != "output" {
		t.Fatalf("stored %+v", fresh)
	}
}
