package agent

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

type probeFunc func(ctx context.Context, up, path string) (int, error)

func (f probeFunc) Probe(ctx context.Context, up, path string) (int, error) { return f(ctx, up, path) }

type statsFunc func(ups []string) metrics.Stats

func (f statsFunc) Stats(ups []string, _ time.Time) metrics.Stats { return f(ups) }

type drillRig struct {
	*Drills
	rt  *runtime.Fake
	evs chan release.Event
}

// newDrill runs shop/web with copies copies and shop/other with one.
func newDrill(t *testing.T, copies int, probe probeFunc) *drillRig {
	t.Helper()
	web := plan.Service{Project: "shop", Name: "web", Port: 80, Replicas: copies, Stable: &plan.Version{ReleaseID: "r1", Container: plan.Container{Image: "web:1"}}}
	other := plan.Service{Project: "shop", Name: "other", Port: 80, Stable: &plan.Version{ReleaseID: "r9", Container: plan.Container{Image: "other:1"}}}
	p := plan.Plan{Services: []plan.Service{web, other, {Project: "zyphron", Name: "server", Port: 80, SelfDeploy: true, Stable: &plan.Version{ReleaseID: "r2"}}},
		Routes: []plan.Route{{Hosts: []string{"shop.example"}, Upstreams: []plan.Upstream{{Service: "shop-web", Port: 80}}}}}
	r := &drillRig{rt: runtime.NewFake(), evs: make(chan release.Event, 16)}
	for _, s := range p.Services[:2] {
		for _, c := range release.VersionContainers(s, *s.Stable) {
			id, err := r.rt.Create(t.Context(), c, release.VersionLabels(s, *s.Stable))
			if err != nil {
				t.Fatal(err)
			}
			_ = r.rt.Start(t.Context(), id)
		}
	}
	r.Drills = &Drills{RT: r.rt, Probe: probe, Plan: func() *plan.Plan { return &p }, Step: 300 * time.Millisecond, Pause: 10 * time.Millisecond, Wait: 2 * time.Second,
		Put: func(evs []release.Event) {
			for _, e := range evs {
				r.evs <- e
			}
		}}
	r.defaults()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return r
}

func (r *drillRig) do(t *testing.T, q plan.Drill) plan.DrillStatus {
	t.Helper()
	q.Project, q.Service = "shop", "web"
	if _, err := r.Ask(plan.DrillAsk{Start: &q}); err != nil {
		t.Fatal(err)
	}
	return r.over(t)
}

func (r *drillRig) over(t *testing.T) plan.DrillStatus {
	t.Helper()
	for range 1000 {
		if st, _ := r.Ask(plan.DrillAsk{}); !st.Running {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the drill does not end")
	return plan.DrillStatus{}
}

func fine(context.Context, string, string) (int, error) { return 200, nil }

func TestDrillRefuses(t *testing.T) {
	r := newDrill(t, 1, fine)
	for want, q := range map[string]plan.Drill{
		"does not run":      {Kind: "load", Project: "shop", Service: "nothing"},
		"Zyphron itself":    {Kind: "load", Project: "zyphron", Service: "server"},
		"1 to 500":          {Kind: "load", Project: "shop", Service: "web", MaxRate: 501},
		"start with /":      {Kind: "load", Project: "shop", Service: "web", Path: "http://elsewhere.example/"},
		"only one copy":     {Kind: "kill", Project: "shop", Service: "web"},
		"load, kill or han": {Kind: "burn", Project: "shop", Service: "web"},
	} {
		if _, err := r.Ask(plan.DrillAsk{Start: &q}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", q, err, want)
		}
	}
	r.Busy = func() string { return "a backup is running" }
	if _, err := r.Ask(plan.DrillAsk{Start: &plan.Drill{Kind: "load", Project: "shop", Service: "web"}}); err == nil {
		t.Error("started next to a backup")
	}
	if len(r.evs) != 0 {
		t.Error("a refused drill was announced")
	}
}

func TestLoadDrillFindsTheLimit(t *testing.T) {
	var flying atomic.Int32
	seen := make(chan string, 10000)
	r := newDrill(t, 2, func(_ context.Context, up, path string) (int, error) {
		seen <- up + path
		// It works on three at a time, 10 ms each: 300 a second at most.
		n := flying.Add(1)
		defer flying.Add(-1)
		time.Sleep(10 * time.Millisecond)
		if n > 3 {
			return 503, nil
		}
		return 200, nil
	})
	r.Step = time.Second
	st := r.do(t, plan.Drill{Kind: "load", Path: "/list", MaxRate: 500})
	if !st.Good || len(st.Steps) == 0 || !strings.Contains(st.Result, "503") || !strings.HasPrefix(st.Result, "with 2 copies, web held ") {
		t.Fatalf("%+v", st)
	}
	if last := st.Steps[len(st.Steps)-1]; last.Held || last.Failed == 0 {
		t.Errorf("the last step %+v", last)
	}
	close(seen)
	ups := map[string]bool{}
	for s := range seen {
		ups[s] = true
	}
	if len(ups) != 2 || !ups["shop-web-r1-2:80/list"] {
		t.Errorf("asked %v", ups)
	}
	if e := <-r.evs; e.Kind != KindDrillStarted {
		t.Error(e)
	}
	if e := <-r.evs; e.Kind != KindDrillDone || e.Numbers["rate"] < 5 || e.Numbers["seconds"] <= 0 {
		t.Error(e)
	}
}

func TestLoadDrillStopsForOthers(t *testing.T) {
	r := newDrill(t, 1, fine)
	r.Stats = statsFunc(func(ups []string) metrics.Stats {
		if ups[0] == "shop-other-r9-1:80" {
			return metrics.Stats{Requests: 50, ErrorRate: 0.2}
		}
		return metrics.Stats{}
	})
	if st := r.do(t, plan.Drill{Kind: "load"}); st.Good || !strings.Contains(st.Result, "visitors of other got errors") || len(st.Steps) != 1 {
		t.Fatalf("%+v", st)
	}
	r.Stats = nil
	r.Memory = func() (uint64, uint64, error) { return 1000, 50, nil }
	if st := r.do(t, plan.Drill{Kind: "load"}); st.Good || !strings.Contains(st.Result, "memory") {
		t.Fatalf("%+v", st)
	}
}

func TestDrillStops(t *testing.T) {
	r := newDrill(t, 1, fine)
	r.Step = time.Minute
	if _, err := r.Ask(plan.DrillAsk{Start: &plan.Drill{Kind: "load", Project: "shop", Service: "web"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Ask(plan.DrillAsk{Start: &plan.Drill{Kind: "load", Project: "shop", Service: "other"}}); err == nil {
		t.Error("two drills at once")
	}
	<-r.evs // it runs
	time.Sleep(50 * time.Millisecond)
	if _, err := r.Ask(plan.DrillAsk{Stop: true}); err != nil {
		t.Fatal(err)
	}
	if st := r.over(t); !strings.Contains(st.Result, "stopped") {
		t.Fatalf("%+v", st)
	}
}

func TestKillDrillTimesTheReturn(t *testing.T) {
	r := newDrill(t, 2, fine)
	r.Visit = func(_ context.Context, host, _ string) (int, error) {
		if host != "shop.example" {
			return 0, errors.New("wrong host")
		}
		return 200, nil
	}
	go func() { // the agent starts it again
		for t.Context().Err() == nil {
			cs, _ := r.rt.List(context.Background())
			for _, c := range cs {
				if !c.Running {
					time.Sleep(100 * time.Millisecond)
					_ = r.rt.Start(context.Background(), c.ID)
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	st := r.do(t, plan.Drill{Kind: "kill"})
	if !st.Good || !strings.Contains(st.Result, "shop-web-r1-2 was ended") || !strings.Contains(st.Result, "visitors noticed nothing") {
		t.Fatalf("%+v", st)
	}
	if !slices.Contains(r.rt.Calls, "KILL shop-web-r1-2") {
		t.Error(r.rt.Calls)
	}
}

// A copy nobody brings back is woken all the same.
func TestHangDrillLeavesNothingFrozen(t *testing.T) {
	var frozen atomic.Bool
	r := newDrill(t, 2, func(_ context.Context, up, _ string) (int, error) {
		if frozen.Load() && up == "shop-web-r1-2:80" {
			return 502, nil
		}
		return 200, nil
	})
	r.Wait = 200 * time.Millisecond
	r.RT = &freezer{Fake: r.rt, frozen: &frozen}
	st := r.do(t, plan.Drill{Kind: "hang"})
	if st.Good || !strings.Contains(st.Result, "did not come back") || frozen.Load() {
		t.Fatalf("%+v, frozen %v", st, frozen.Load())
	}
	// One that serves from a child process does not hang at all.
	r.RT = r.rt
	if st := r.do(t, plan.Drill{Kind: "hang"}); st.Good || !strings.Contains(st.Result, "another process") {
		t.Fatalf("%+v", st)
	}
}

type freezer struct {
	*runtime.Fake
	frozen *atomic.Bool
}

func (f *freezer) Signal(ctx context.Context, id, sig string) error {
	f.frozen.Store(sig == "STOP")
	return f.Fake.Signal(ctx, id, sig)
}

// It reaches Caddy whatever the host's name leads to, and trusts what a browser
// would.
func TestVisitor(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "shop.example" || r.URL.Path != "/x" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	if code, err := Visitor(srv.Listener.Addr().String(), false)(t.Context(), "shop.example", "/x"); err != nil || code != http.StatusFound {
		t.Fatal(code, err)
	}
	sec := httptest.NewUnstartedServer(h)
	sec.Config.ErrorLog = log.New(io.Discard, "", 0)
	sec.StartTLS()
	defer sec.Close()
	if _, err := Visitor(sec.Listener.Addr().String(), true)(t.Context(), "shop.example", "/x"); err == nil {
		t.Fatal("a certificate nobody trusts was accepted")
	}
}
