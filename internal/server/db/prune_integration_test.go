//go:build integration

package db

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

func TestPrune(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	now := time.Now()
	old := now.Add(-KeepEvents - time.Hour)
	var evs []release.Event
	add := func(id, service, kind, subject string, at time.Time) {
		evs = append(evs, release.Event{ID: id, Service: service, Kind: kind, Subject: subject, At: at})
	}
	add("gone", "a-b", "release.promoted", "", old)
	add("recent", "a-b", "release.promoted", "", now)
	add("closed", "a-b", "incident.service_down", "", old)
	add("closes", "a-b", "incident.service_down.resolved", "", old.Add(time.Minute))
	add("x", "a-b", "cron.failed", "x", old) // still open: kept
	add("y", "a-b", "cron.failed", "y", old)
	add("y-ok", "a-b", "cron.failed.resolved", "y", old.Add(time.Minute))
	if _, err := d.RecordEvents(ctx, evs); err != nil {
		t.Fatal(err)
	}
	for range KeepPlans + 5 {
		if _, err := d.PutPlan(ctx, plan.Plan{}); err != nil {
			t.Fatal(err)
		}
	}
	id, err := d.CreateRun(ctx, Run{Project: "a", Service: "b", Trigger: "manual"}, []string{"build"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AppendRunLog(ctx, id, "build", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.pool.Exec(ctx, `update run_logs set at = $1`, now.Add(-KeepLogs-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	got, err := d.EventsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	if !slices.Equal(ids, []string{"recent", "x"}) {
		t.Errorf("kept %v", ids)
	}
	if left, err := d.OpenProblems(ctx); err != nil || len(left) != 1 || left[0].Subject != "x" {
		t.Errorf("open %+v %v", left, err)
	}
	var plans int
	if err := d.pool.QueryRow(ctx, `select count(*) from plan_revisions`).Scan(&plans); err != nil || plans != KeepPlans {
		t.Errorf("%d plans %v", plans, err)
	}
	if _, err := d.LatestPlan(ctx); err != nil {
		t.Error(err)
	}
	if logs, err := d.RunLogs(ctx, id, 0); err != nil || len(logs) != 0 {
		t.Errorf("logs %v %v", logs, err)
	}
	if _, err := d.GetRun(ctx, id); err != nil {
		t.Errorf("the run itself is recent: %v", err)
	}
	if n, err := d.Prune(ctx, now); err != nil || n != 0 {
		t.Errorf("again: %d %v", n, err)
	}
}
