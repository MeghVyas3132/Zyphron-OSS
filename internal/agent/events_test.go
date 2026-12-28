package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// eventServer serves plan p (while up) and records delivered events by id.
type eventServer struct {
	srv  *httptest.Server
	down atomic.Bool
	mu   sync.Mutex
	got  map[string]int
	kind map[string]bool
	plan plan.Plan
}

func newEventServer(t *testing.T, p plan.Plan) *eventServer {
	e := &eventServer{got: map[string]int{}, kind: map[string]bool{}, plan: p}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.down.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/v1/agent/plan":
			if r.URL.Query().Get("after") == "0" {
				_ = json.NewEncoder(w).Encode(e.plan)
				return
			}
			time.Sleep(20 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
		case "/v1/agent/events":
			var evs []release.Event
			if err := json.NewDecoder(r.Body).Decode(&evs); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			e.mu.Lock()
			for _, ev := range evs {
				e.got[ev.ID]++
				e.kind[ev.Kind] = true
			}
			e.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func TestEventsQueuedWhileServerDown(t *testing.T) {
	e := newEventServer(t, plan.Plan{})
	e.down.Store(true)
	q := &EventQueue{Dir: t.TempDir()}
	evs := []release.Event{{ID: "demo-web-r2-1", Kind: release.KindStarted}, {ID: "demo-web-r2-2", Kind: release.KindStep}}
	if err := q.Put(evs); err != nil {
		t.Fatal(err)
	}
	c := Client{BaseURL: e.srv.URL, Token: "agent-t"}
	if err := q.Deliver(context.Background(), c); err == nil {
		t.Fatal("delivery to a down server reported success")
	}
	if files, _ := os.ReadDir(q.Dir); len(files) != 2 {
		t.Fatalf("queue lost events while the server was down: %d files", len(files))
	}
	e.down.Store(false)
	if err := q.Deliver(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if err := q.Deliver(context.Background(), c); err != nil { // nothing left
		t.Fatal(err)
	}
	if files, _ := os.ReadDir(q.Dir); len(files) != 0 {
		t.Fatalf("delivered events still queued: %d", len(files))
	}
	if e.got["demo-web-r2-1"] != 1 || e.got["demo-web-r2-2"] != 1 {
		t.Fatalf("deliveries: %v", e.got)
	}
}

// fixedStats says every version is healthy and busy.
type fixedStats struct{}

func (fixedStats) Stats([]string, time.Time) metrics.Stats {
	return metrics.Stats{Requests: 1000, P95: 20 * time.Millisecond}
}

func canaryPlan() plan.Plan {
	pol := plan.DefaultReleasePolicy()
	pol.ReadyPasses, pol.MinRequests, pol.MinSamples = 1, 1, 1
	pol.StepHold, pol.Watch = plan.Duration(60*time.Millisecond), plan.Duration(60*time.Millisecond)
	return plan.Plan{Revision: 5, Networks: []string{"zyphron"},
		Services: []plan.Service{{Project: "demo", Name: "web", Port: 8080, Strategy: plan.StrategyCanary, Release: &pol,
			Stable:    &plan.Version{ReleaseID: "r1", Container: plan.Container{Image: "web:1", Networks: []string{"zyphron"}}},
			Candidate: &plan.Version{ReleaseID: "r2", Container: plan.Container{Image: "web:2", Networks: []string{"zyphron"}}}}},
		Routes: []plan.Route{{Hosts: []string{"demo.zyphron.example"}, Upstreams: []plan.Upstream{{Service: "demo-web", Port: 8080, Weight: 1}}}},
	}
}

func releaseCfg(t *testing.T, url string, rt runtime.Runtime, px ProxyApplier) Config {
	c := cfg(t, url, rt, px)
	c.Metrics = fixedStats{}
	c.ReleaseTick = 10 * time.Millisecond
	return c
}

// shares extracts version -> weight from one applied route set.
func shares(routes []plan.Route) map[string]int {
	out := map[string]int{}
	for _, r := range routes {
		for _, u := range r.Upstreams {
			out[u.Service] += u.Weight
		}
	}
	return out
}

func (r *recordingProxy) saw(want map[string]int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, routes := range r.routes {
		got := shares(routes)
		if len(got) == len(want) {
			ok := true
			for k, v := range want {
				if got[k] != v {
					ok = false
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

func TestWeightsReachProxy(t *testing.T) {
	rt, px := runtime.NewFake(), &recordingProxy{}
	e := newEventServer(t, canaryPlan())
	runFor(t, releaseCfg(t, e.srv.URL, rt, px), 2*time.Second)
	for _, want := range []map[string]int{
		{"demo-web-r1-1": 95, "demo-web-r2-1": 5},
		{"demo-web-r1-1": 75, "demo-web-r2-1": 25},
		{"demo-web-r1-1": 50, "demo-web-r2-1": 50},
		{"demo-web-r2-1": 100},
	} {
		if !px.saw(want) {
			px.mu.Lock()
			t.Fatalf("proxy never saw %v; saw %d configs, last %v", want, len(px.routes), shares(px.routes[len(px.routes)-1]))
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.kind[release.KindPromoted] {
		t.Fatalf("no promoted event delivered: %v", e.kind)
	}
}

func TestReleaseContinuesWithServerDown(t *testing.T) {
	rt, px := runtime.NewFake(), &recordingProxy{}
	e := newEventServer(t, canaryPlan())
	c := releaseCfg(t, e.srv.URL, rt, px)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { _ = Run(ctx, c); close(done) }()
	// The plan arrives, then the server goes away for the whole release. The
	// deadlines are bounds for a loaded CI runner (the release takes ~300 ms).
	for deadline := time.Now().Add(5 * time.Second); !px.saw(map[string]int{"demo-web-r1-1": 95, "demo-web-r2-1": 5}); {
		if time.Now().After(deadline) {
			t.Fatal("release never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.down.Store(true)
	for deadline := time.Now().Add(5 * time.Second); !px.saw(map[string]int{"demo-web-r2-1": 100}); {
		if time.Now().After(deadline) {
			t.Fatal("release did not finish while the server was down")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // the watch ends: promoted, still queued
	e.down.Store(false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.mu.Lock()
		promoted := e.kind[release.KindPromoted]
		e.mu.Unlock()
		if promoted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queued events not delivered after the server came back")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, n := range e.got {
		if n != 1 {
			t.Fatalf("event %s delivered %d times", id, n)
		}
	}
}

func TestOrphanVersionContainersRemoved(t *testing.T) {
	rt := runtime.NewFake()
	s := canaryPlan().Services[0]
	c := release.VersionContainers(s, *s.Stable)[0]
	c.Service = "gone-web"
	c.Name = "gone-web-r1-1"
	id, _ := rt.Create(context.Background(), c, map[string]string{LabelManaged: "true", LabelService: "gone-web", LabelRelease: "r1"})
	_ = rt.Start(context.Background(), id)
	e := newEventServer(t, canaryPlan())
	runFor(t, releaseCfg(t, e.srv.URL, rt, nil), 300*time.Millisecond)
	if _, ok := rt.Get(id); ok {
		t.Fatal("version container of a service no longer in the plan was kept")
	}
}

func TestRestartKeepsRoutesInProxy(t *testing.T) {
	rt := runtime.NewFake()
	p := canaryPlan()
	p.Services[0].Candidate = nil // r1 serves, nothing in progress
	e := newEventServer(t, p)
	c := releaseCfg(t, e.srv.URL, rt, &recordingProxy{})
	runFor(t, c, 300*time.Millisecond)

	// The agent restarts: every config it pushes must keep the route to r1.
	px := &recordingProxy{}
	c.Proxy = px
	runFor(t, c, 300*time.Millisecond)
	px.mu.Lock()
	defer px.mu.Unlock()
	if len(px.routes) == 0 {
		t.Fatal("nothing applied after restart")
	}
	for i, routes := range px.routes {
		if len(routes) == 0 {
			t.Fatalf("config %d after restart has no routes: the site would 404", i)
		}
	}
}
