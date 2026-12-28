//go:build integration

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

func TestLearning(t *testing.T) {
	e := newEnv(t, 4000)
	e.setup()
	ctx := context.Background()
	e.call("PUT", "/v1/projects/demo/services/web", `{"max_replicas":4,"memory_mb":300,"cpus":1}`, http.StatusOK)
	deploy := func(image string) (id, strategy string) {
		t.Helper()
		id = e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"`+image+`"}`, http.StatusCreated)["release"].(string)
		return id, e.plan().Services[0].EffectiveStrategy()
	}
	first, _ := deploy("web:1")
	e.promote(first)

	// Six days of 1200 requests a minute, 1000 of which keep a core busy. The
	// minutes are added up to hours the way the server does it.
	now := time.Now().Truncate(time.Hour).Add(40 * time.Minute)
	var ps []plan.MetricPoint
	for at := now.Add(-6 * 24 * time.Hour); at.Before(now.Add(-40 * time.Minute)); at = at.Add(10 * time.Minute) {
		ps = append(ps, plan.MetricPoint{At: at.UTC(), Subject: plan.ServiceSubject("demo-web"), Copies: 2, Requests: 12000, CPU: 1.2, Mem: 200 << 20, MemMax: 220 << 20})
	}
	if err := e.d.PutMetrics(ctx, ps); err != nil {
		t.Fatal(err)
	}
	if err := e.d.RollMetrics(ctx, now.Add(-7*24*time.Hour), now); err != nil {
		t.Fatal(err)
	}
	s := e.rel.s
	if err := s.learn(ctx, now); err != nil {
		t.Fatal(err)
	}
	l := s.knows("demo-web")
	if rate, ok := l.At(now); !ok || rate < 1190 || rate > 1210 || l.PerCore < 990 || l.PerCore > 1010 {
		t.Fatalf("usual %v %v, a core %v from %d hours", rate, ok, l.PerCore, l.Hours)
	}

	// 1200 a minute need 1.2 cores, so three copies at half load: made ready.
	if err := s.scale(ctx, now); err != nil {
		t.Fatal(err)
	}
	if n := e.plan().Services[0].Replicas; n != 3 {
		t.Fatalf("%d copies ahead of the usual rush", n)
	}
	// Enough visitors to judge a few of them: a canary, though nobody asked.
	id, strategy := deploy("web:2")
	if strategy != plan.StrategyCanary {
		t.Fatalf("released %s", strategy)
	}
	e.promote(id)

	// Half an hour with nearly nobody.
	count := func(kind string) (n int) {
		for _, k := range strings.Fields(e.kinds()) {
			if k == kind {
				n++
			}
		}
		return n
	}
	half := func(at time.Time, requests int) {
		t.Helper()
		var ps []plan.MetricPoint
		for m := 1; m <= 30; m++ {
			ps = append(ps, plan.MetricPoint{At: at.Add(-time.Duration(m) * time.Minute).UTC(), Subject: plan.ServiceSubject("demo-web"), Copies: 3, Requests: requests})
		}
		if err := e.d.PutMetrics(ctx, ps); err != nil {
			t.Fatal(err)
		}
		for range 2 { // says it once
			if err := s.unusual(ctx, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	half(now, 5)
	if count(ops.KindTrafficLow) != 1 {
		t.Fatalf("visitors stay away: %s", e.kinds())
	}
	half(now.Add(40*time.Minute), 1100)
	if count(ops.KindTrafficLow+".resolved") != 1 {
		t.Fatalf("visitors are back: %s", e.kinds())
	}

	e.call("POST", "/v1/projects/demo/services/nope/forget", "", http.StatusNotFound)
	e.call("POST", "/v1/projects/demo/services/web/forget", "", http.StatusNoContent)
	if _, ok := s.knows("demo-web").At(now); ok {
		t.Fatal("it was not forgotten")
	}
	if id, strategy := deploy("web:3"); strategy != plan.StrategyBlueGreen {
		t.Fatalf("%s released %s knowing nothing", id, strategy)
	}
}
