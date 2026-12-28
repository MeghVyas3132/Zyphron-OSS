//go:build integration

package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

// served stores a minute of requests of demo-web, ago before now.
func (e *env) served(ago time.Duration, requests, errors int) {
	e.t.Helper()
	now := time.Now()
	p := plan.MetricPoint{At: now.Add(-ago).Truncate(time.Minute).UTC(), Subject: plan.ServiceSubject("demo-web"), Requests: requests, Errors: errors}
	if err := e.d.PutMetrics(context.Background(), []plan.MetricPoint{p}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.d.RollMetrics(context.Background(), now.Add(-7*24*time.Hour), now); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) kinds() string {
	e.t.Helper()
	evs, err := e.d.EventsAfter(context.Background(), 0, 100)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, x := range evs {
		out = append(out, x.Kind)
	}
	return strings.Join(out, " ")
}

func TestErrorBudgetHoldsReleases(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	first := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)["release"].(string)
	e.promote(first)
	deploy := func(body string, want int) map[string]any {
		return e.call("POST", "/v1/projects/demo/services/web/deploy", body, want)
	}
	strategy := func() string {
		p := e.plan()
		for _, s := range p.Services {
			if s.ID() == "demo-web" {
				return s.EffectiveStrategy()
			}
		}
		return ""
	}
	finish := func(out map[string]any) { e.promote(out["release"].(string)) }

	e.call("PUT", "/v1/projects/demo/services/web", `{"slo":80}`, http.StatusBadRequest)
	e.served(48*time.Hour, 100000, 80) // read from the hours
	e.served(3*time.Hour, 0, 0)
	list, err := SLOs(ctx, e.d, ops.SLOWindow, time.Now())
	if err != nil || len(list) != 1 || list[0].Own || list[0].Target != 99.5 || list[0].Requests != 100000 || list[0].Errors != 80 || list[0].Left != 0.84 {
		t.Fatalf("%+v %v", list, err)
	}

	// 80 of the 100 failures that 99.9% allows: in steps, unless asked otherwise.
	e.call("PUT", "/v1/projects/demo/services/web", `{"slo":99.9}`, http.StatusOK)
	out := deploy(`{"image":"web:2"}`, http.StatusCreated)
	if s := strategy(); s != plan.StrategyCanary {
		t.Errorf("a low budget released %s", s)
	}
	finish(out)
	out = deploy(`{"image":"web:3","strategy":"blue-green"}`, http.StatusCreated)
	if s := strategy(); s != plan.StrategyBlueGreen {
		t.Errorf("the strategy asked for became %s", s)
	}
	finish(out)

	// Spent: releases wait, for the owner and for a pipeline.
	e.served(2*time.Hour, 1000, 100) // read from the minutes
	if msg := fmt.Sprint(deploy(`{"image":"web:4"}`, http.StatusConflict)["error"]); !strings.Contains(msg, "--override") || !strings.Contains(msg, "101000 requests") {
		t.Errorf("message %q", msg)
	}
	if strings.Contains(e.kinds(), ops.KindHeld) {
		t.Error("the owner saw the refusal: no need to report it")
	}
	if _, err := e.rel.CreateRelease(ctx, "demo", "web", "web:4", ""); !isHeld(err) {
		t.Fatalf("a pipeline released: %v", err)
	}
	if !strings.Contains(e.kinds(), ops.KindHeld) {
		t.Error("nobody heard that the pipeline's release waits")
	}

	// A rollback always goes, and so does the fix of an open incident.
	finish(e.call("POST", "/v1/projects/demo/services/web/rollback", `{"release":"`+first+`"}`, http.StatusCreated))
	e.record(release.Event{Service: "demo-web", Kind: "incident.errors_high"})
	finish(deploy(`{"image":"web:5"}`, http.StatusCreated))
	e.record(release.Event{Service: "demo-web", Kind: "incident.errors_high.resolved"})
	deploy(`{"image":"web:6"}`, http.StatusConflict)

	// A reason lets it out, and is written down.
	finish(deploy(`{"image":"web:6","override":"legal text"}`, http.StatusCreated))
	if evs, _ := e.d.EventsAfter(ctx, 0, 100); !strings.Contains(fmt.Sprint(evs), "legal text") || !strings.Contains(e.kinds(), ops.KindOverridden) {
		t.Error("the reason is not in the feed")
	}
	// Without a target nothing is held.
	e.call("PUT", "/v1/projects/demo/services/web", `{"slo":0}`, http.StatusOK)
	deploy(`{"image":"web:7"}`, http.StatusCreated)

	rep, err := Report(ctx, e.d, time.Now().Add(-7*24*time.Hour), time.Now())
	if err != nil || !strings.Contains(rep.Text(), "Reliability:\n  demo-web: 99.8") {
		t.Errorf("%v\n%s", err, rep.Text())
	}
}

func TestWatchBurn(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	feed := func(ctx context.Context, evs []release.Event) {
		if _, err := e.d.RecordEvents(ctx, evs); err != nil {
			t.Error(err)
		}
	}
	tick := func(at time.Time, want string) {
		t.Helper()
		if err := WatchBurn(ctx, e.d, feed, at); err != nil {
			t.Fatal(err)
		}
		if got := e.kinds(); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	now := time.Now()
	tick(now, "")
	e.served(2*time.Minute, 200, 50)
	tick(now, ops.KindBurn)
	tick(now.Add(time.Minute), ops.KindBurn) // once
	tick(now.Add(40*time.Minute), ops.KindBurn+" "+ops.KindBurn+".resolved")
	e.record(release.Event{Service: "gone-app", Kind: ops.KindBurn})
	tick(now.Add(41*time.Minute), strings.Join([]string{ops.KindBurn, ops.KindBurn + ".resolved", ops.KindBurn, ops.KindBurn + ".resolved"}, " "))
}
