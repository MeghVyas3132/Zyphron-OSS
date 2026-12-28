//go:build integration

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

func TestAutoscaling(t *testing.T) {
	e := newEnv(t, 2000)
	e.setup()
	ctx := context.Background()
	put := func(svc, body string, want int) {
		t.Helper()
		e.call("PUT", "/v1/projects/demo/services/"+svc, body, want)
	}
	put("job", `{"max_replicas":3}`, http.StatusBadRequest) // a worker
	put("db", `{"port":1,"max_replicas":3,"volumes":[{"source":"d","target":"/d"}]}`, http.StatusBadRequest)
	put("web", `{"replicas":2,"max_replicas":1}`, http.StatusBadRequest)
	put("web", `{"max_replicas":4,"memory_mb":300,"cpus":1}`, http.StatusOK)
	e.promote(e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)["release"].(string))

	now := time.Now().Truncate(time.Minute)
	minutes := func(from, to int, cpu float64, copies int) { // minutes before now
		var ps []plan.MetricPoint
		for m := from; m > to; m-- {
			ps = append(ps, plan.MetricPoint{At: now.Add(-time.Duration(m) * time.Minute).UTC(), Subject: plan.ServiceSubject("demo-web"), CPU: cpu, Copies: copies})
		}
		if err := e.d.PutMetrics(ctx, ps); err != nil {
			t.Fatal(err)
		}
	}
	tick := func(want int, kinds string) {
		t.Helper()
		if err := e.rel.s.scale(ctx, now); err != nil {
			t.Fatal(err)
		}
		if got := e.plan().Services[0]; got.Replicas != want || got.EffectiveStrategy() != plan.StrategyBlueGreen {
			t.Fatalf("%d copies released %s, want %d", got.Replicas, got.EffectiveStrategy(), want)
		}
		var seen []string
		for _, k := range strings.Fields(e.kinds()) {
			if strings.HasPrefix(k, "scale.") || strings.HasPrefix(k, ops.KindOverloaded) {
				seen = append(seen, k)
			}
		}
		if got := strings.Join(seen, " "); got != kinds {
			t.Fatalf("events %q, want %q", got, kinds)
		}
	}
	tick(1, "")
	minutes(3, 0, 0.9, 1)
	tick(2, "scale.up")
	tick(2, "scale.up") // once
	// 5 minutes on it is still busy: 4 copies are wanted, but with 3 of 300 MB
	// the 2000 MB still hold a release of 3 more, and with 4 they do not.
	now = now.Add(5 * time.Minute)
	minutes(4, 0, 2, 2)
	tick(3, "scale.up scale.up")
	// Then nothing more fits, and after ten full minutes the owner hears it.
	now = now.Add(12 * time.Minute)
	minutes(11, 0, 3, 3)
	tick(3, "scale.up scale.up incident.overloaded")
	if evs, _ := e.d.OpenProblems(ctx); len(evs) != 1 || !strings.Contains(evs[0].Message, "kept for releases") {
		t.Fatalf("%+v", evs)
	}
	// Another service needs the room: the copies were only lent.
	put("api", `{"port":80,"memory_mb":200}`, http.StatusOK)
	e.promote(e.call("POST", "/v1/projects/demo/services/api/deploy", `{"image":"api:1"}`, http.StatusCreated)["release"].(string))
	now = now.Add(time.Minute)
	minutes(1, 0, 3, 3)
	tick(3, "scale.up scale.up incident.overloaded") // 1100 + 900 = 2000 still fits
	put("api", `{"memory_mb":300}`, http.StatusOK)
	tick(2, "scale.up scale.up incident.overloaded scale.down")
	// It calms down.
	now = now.Add(12 * time.Minute)
	minutes(11, 0, 0.1, 2)
	tick(1, "scale.up scale.up incident.overloaded scale.down scale.down incident.overloaded.resolved")

	// Nothing moves during a release or while the service is down.
	now = now.Add(5 * time.Minute)
	minutes(3, 0, 1, 1)
	e.record(release.Event{Service: "demo-web", Kind: "incident.service_down"})
	tick(1, "scale.up scale.up incident.overloaded scale.down scale.down incident.overloaded.resolved")
	e.record(release.Event{Service: "demo-web", Kind: "incident.service_down.resolved"})
	rel := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:2"}`, http.StatusCreated)["release"].(string)
	tick(1, "scale.up scale.up incident.overloaded scale.down scale.down incident.overloaded.resolved")
	e.promote(rel)

	// The machine's own limits.
	if err := e.d.RecordAgentStatus(ctx, plan.Status{Host: &plan.HostReading{CPUs: 4, MemoryTotal: 4 << 30, MemoryAvailable: 500 << 20}}); err != nil {
		t.Fatal(err)
	}
	tick(1, "scale.up scale.up incident.overloaded scale.down scale.down incident.overloaded.resolved")
	if err := e.d.RecordAgentStatus(ctx, plan.Status{Host: &plan.HostReading{CPUs: 4, MemoryTotal: 4 << 30, MemoryAvailable: 2 << 30}}); err != nil {
		t.Fatal(err)
	}
	tick(2, "scale.up scale.up incident.overloaded scale.down scale.down incident.overloaded.resolved scale.up")
	// Turned off, it is back at what the owner asked for.
	put("web", `{"max_replicas":0}`, http.StatusOK)
	if got := e.plan().Services[0].Replicas; got != 1 {
		t.Fatalf("%d copies after it was turned off", got)
	}
}
