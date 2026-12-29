//go:build integration

package db

import (
	"context"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

func open(t *testing.T) *DB {
	t.Helper()
	url, _ := testutil.StartPostgres(t)
	d, err := Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if err := d.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return d
}

func samplePlan() plan.Plan {
	return plan.Plan{
		Containers: []plan.Container{{Service: "web", Name: "web", Image: "traefik/whoami:v1.10"}},
		Routes:     []plan.Route{{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "web", Port: 80, Weight: 1}}}},
	}
}

func TestDB(t *testing.T) {
	d := open(t)
	ctx := context.Background()

	t.Run("MigrateIdempotent", func(t *testing.T) {
		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("second migrate: %v", err)
		}
		var n int
		if err := d.pool.QueryRow(ctx, "select count(*) from schema_migrations where version = 1").Scan(&n); err != nil || n != 1 {
			t.Fatalf("version 1 rows = %d err=%v", n, err)
		}
	})

	t.Run("AdvanceRevisions", func(t *testing.T) {
		if rev, err := d.LatestRevision(ctx); err != nil || rev != 0 {
			t.Fatalf("empty LatestRevision = %d, %v", rev, err)
		}
		if err := d.AdvanceRevisions(ctx, 0); err != nil {
			t.Fatalf("advance to 0 on an empty table: %v", err)
		}
	})

	t.Run("NoPlanYet", func(t *testing.T) {
		if _, err := d.LatestPlan(ctx); err != ErrNoPlan {
			t.Fatalf("want ErrNoPlan, got %v", err)
		}
	})

	t.Run("PutPlanAssignsIncreasingRevisions", func(t *testing.T) {
		r1, err := d.PutPlan(ctx, samplePlan())
		if err != nil {
			t.Fatal(err)
		}
		r2, err := d.PutPlan(ctx, samplePlan())
		if err != nil {
			t.Fatal(err)
		}
		if r2 <= r1 {
			t.Fatalf("revisions not increasing: %d then %d", r1, r2)
		}
		latest, err := d.LatestPlan(ctx)
		if err != nil || latest.Revision != r2 || latest.Containers[0].Service != "web" {
			t.Fatalf("latest = %+v err=%v", latest, err)
		}
	})

	t.Run("PutPlanRejectsInvalid", func(t *testing.T) {
		p := samplePlan()
		p.Containers[0].Image = ""
		if _, err := d.PutPlan(ctx, p); err == nil {
			t.Fatal("invalid plan stored")
		}
	})

	t.Run("WaitForPlanAfterWakesOnPut", func(t *testing.T) {
		latest, _ := d.LatestPlan(ctx)
		got := make(chan int64, 1)
		go func() {
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			p, ok, err := d.WaitForPlanAfter(wctx, latest.Revision)
			if err != nil || !ok {
				got <- -1
				return
			}
			got <- p.Revision
		}()
		time.Sleep(200 * time.Millisecond)
		start := time.Now()
		rev, err := d.PutPlan(ctx, samplePlan())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case r := <-got:
			if r != rev {
				t.Fatalf("waiter got revision %d, want %d", r, rev)
			}
			if time.Since(start) > time.Second {
				t.Fatalf("waiter woke after %s", time.Since(start))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("waiter never woke")
		}
	})

	t.Run("WaitForPlanAfterTimesOut", func(t *testing.T) {
		latest, _ := d.LatestPlan(ctx)
		wctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		_, ok, err := d.WaitForPlanAfter(wctx, latest.Revision)
		if err != nil || ok {
			t.Fatalf("want ok=false err=nil on timeout, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("TokensHashedAndChecked", func(t *testing.T) {
		plain, err := d.CreateToken(ctx, KindAgent)
		if err != nil {
			t.Fatal(err)
		}
		var raw int
		if err := d.pool.QueryRow(ctx, "select count(*) from tokens where hash::text like '%' || $1 || '%'", plain).Scan(&raw); err != nil || raw != 0 {
			t.Fatalf("raw token stored: %d %v", raw, err)
		}
		if ok, err := d.CheckToken(ctx, plain, KindAgent); err != nil || !ok {
			t.Fatalf("valid token rejected: %v %v", ok, err)
		}
		if ok, _ := d.CheckToken(ctx, plain, KindOwner); ok {
			t.Fatal("agent token accepted as owner")
		}
		if ok, _ := d.CheckToken(ctx, plain+"x", KindAgent); ok {
			t.Fatal("wrong token accepted")
		}
		if err := d.RevokeToken(ctx, plain); err != nil {
			t.Fatal(err)
		}
		if ok, _ := d.CheckToken(ctx, plain, KindAgent); ok {
			t.Fatal("revoked token accepted")
		}
		watch, err := d.CreateToken(ctx, KindWatch)
		if err != nil {
			t.Fatal(err)
		}
		live, err := d.Tokens(ctx)
		if err != nil || len(live) == 0 {
			t.Fatal(live, err)
		}
		id := live[len(live)-1].ID
		if ok, err := d.RevokeOwnerToken(ctx, id); err != nil || ok {
			t.Fatalf("a watch token revoked as an owner's: %v %v", ok, err)
		}
		if kind, err := d.RevokeTokenID(ctx, id); err != nil || kind != KindWatch {
			t.Fatalf("revoked %q %v", kind, err)
		}
		if ok, _ := d.CheckToken(ctx, watch, KindWatch); ok {
			t.Fatal("revoked watch token accepted")
		}
		if kind, err := d.RevokeTokenID(ctx, id); err != nil || kind != "" {
			t.Fatalf("revoked twice: %q %v", kind, err)
		}
		if _, err := d.CreateToken(ctx, "root"); err == nil {
			t.Fatal("unknown token kind accepted")
		}
	})

	t.Run("AgentStatusAndAudit", func(t *testing.T) {
		st := plan.Status{Revision: 7, Started: []string{"web"}, Errors: map[string]string{"api": "pull failed"}, ObservedAt: time.Now().UTC()}
		if err := d.RecordAgentStatus(ctx, st); err != nil {
			t.Fatal(err)
		}
		got, err := d.AgentStatus(ctx)
		if err != nil || got.Revision != 7 || got.Errors["api"] != "pull failed" {
			t.Fatalf("status = %+v err=%v", got, err)
		}
		// A report that arrives late (sent before st) does not replace it.
		old := plan.Status{Revision: 6, ObservedAt: st.ObservedAt.Add(-time.Second)}
		if err := d.RecordAgentStatus(ctx, old); err != nil {
			t.Fatal(err)
		}
		if got, _ := d.AgentStatus(ctx); got.Revision != 7 {
			t.Fatalf("an older report replaced a newer one: %+v", got)
		}
		if err := d.Audit(ctx, "owner", "plan.put", map[string]any{"revision": 7}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("AdvanceRevisionsPastAgent", func(t *testing.T) {
		cur, err := d.LatestRevision(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := d.AdvanceRevisions(ctx, cur+100); err != nil {
			t.Fatal(err)
		}
		if err := d.AdvanceRevisions(ctx, cur+5); err != nil { // never moves backwards
			t.Fatal(err)
		}
		rev, err := d.PutPlan(ctx, samplePlan())
		if err != nil || rev != cur+101 {
			t.Fatalf("PutPlan after advance = %d, %v; want %d", rev, err, cur+101)
		}
		if got, _ := d.LatestRevision(ctx); got != cur+101 {
			t.Fatalf("LatestRevision = %d", got)
		}
	})

	t.Run("EventsIdempotent", func(t *testing.T) {
		evs := []release.Event{
			{ID: "demo-web-r2-1", Service: "demo-web", Release: "r2", Kind: release.KindStarted, Message: "m", At: time.Now()},
			{ID: "demo-web-r2-2", Service: "demo-web", Release: "r2", Kind: release.KindStep, Message: "m",
				Numbers: map[string]float64{"weight": 5}, At: time.Now()},
		}
		for i := 0; i < 2; i++ {
			fresh, err := d.RecordEvents(ctx, evs)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[int]int{0: 2, 1: 0}[i]; len(fresh) != want {
				t.Fatalf("delivery %d: %d new events, want %d", i, len(fresh), want)
			}
		}
		tl, err := d.ReleaseTimeline(ctx, "demo-web", "r2")
		if err != nil || len(tl) != 2 || tl[0].Kind != release.KindStarted || tl[1].Numbers["weight"] != 5 {
			t.Fatalf("timeline = %+v, %v", tl, err)
		}
		var n int
		if err := d.pool.QueryRow(ctx, "select count(*) from events where service = 'demo-web'").Scan(&n); err != nil || n != 2 {
			t.Fatalf("events = %d, %v", n, err)
		}
	})
}
