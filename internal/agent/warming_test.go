package agent

import (
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func TestANewCopyGetsNoVisitorsUntilItIsReady(t *testing.T) {
	s := webService(3)
	s.Candidate = nil
	w := newWard(t)
	first := w.add(s, 1)
	p := plan.Plan{Services: []plan.Service{s}, Routes: []plan.Route{route()}}
	now := time.Now()
	warm := &warming{rt: w.rt, probe: w, now: func() time.Time { return now }}
	want := func(when string, n int) {
		t.Helper()
		now = now.Add(3 * time.Second)
		rs, err := effectiveRoutes(t.Context(), w.rt, p, map[string]map[string]int{"demo-web": {"r1": 100}}, warm)
		if err != nil || len(rs) != 1 || len(rs[0].Upstreams) != n {
			t.Fatalf("%s: %+v %v, want %d upstreams", when, rs, err, n)
		}
	}
	w.codes["demo-web-r1-1"] = 503
	want("the only copy serves whatever it answers", 1)
	delete(w.codes, "demo-web-r1-1")
	w.codes["demo-web-r1-2"] = 503 // it accepts connections, but is not ready
	w.add(s, 2)
	w.add(s, 3)
	want("two joined, one is ready", 2)
	delete(w.codes, "demo-web-r1-2")
	want("both are ready", 3)
	w.codes["demo-web-r1-2"] = 503
	want("one bad answer later on takes nobody out", 3)
	want("a second one does", 2)
	w.codes["demo-web-r1-3"] = 503
	want("one bad answer of another", 2)
	want("never more than half of them", 2)
	delete(w.codes, "demo-web-r1-3")
	delete(w.codes, "demo-web-r1-2")
	want("one good answer is not enough", 2)
	want("two are", 3)

	// What fails while a release is judged stays in sight.
	s.Candidate = &plan.Version{ReleaseID: "r2"}
	p.Services[0] = s
	w.codes["demo-web-r1-2"] = 503
	want("a release goes on", 3)
	want("a release still goes on", 3)
	s.Candidate = nil
	p.Services[0] = s
	delete(w.codes, "demo-web-r1-2")

	// An agent that starts while every copy fails leaves none out.
	for _, n := range []string{"1", "2", "3"} {
		w.codes["demo-web-r1-"+n] = 500
	}
	warm = &warming{rt: w.rt, probe: w, now: warm.now}
	want("all fail", 3)
	if err := w.rt.Remove(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	want("one is gone", 2)
}

// A copy that crashed and is back within a moment is as cold as a new one.
func TestARestartedCopyWarmsUpAgain(t *testing.T) {
	for status, want := range map[string]time.Duration{"Up Less than a second": 0, "Up 1 second": time.Second, "Up 42 seconds (healthy)": 42 * time.Second,
		"Up 2 minutes": -1, "Up About a minute": -1, "Exited (1) 3 seconds ago": -1, "": -1} {
		if got, ok := upFor(status); ok != (want >= 0) || ok && got != want {
			t.Errorf("%q: %v %v", status, got, ok)
		}
	}
	s := webService(2)
	s.Candidate = nil
	w := newWard(t)
	ids := []string{w.add(s, 1), w.add(s, 2)}
	now := time.Now()
	warm := &warming{rt: w.rt, probe: w, now: func() time.Time { return now }}
	look := func(status string) int {
		now = now.Add(3 * time.Second)
		obs := []runtime.Observed{{ID: ids[0], Name: "demo-web-r1-1", Status: "Up 2 hours"}, {ID: ids[1], Name: "demo-web-r1-2", Status: status}}
		run := map[string]bool{}
		for i := range obs {
			obs[i].Labels = map[string]string{LabelService: "demo-web", LabelRelease: "r1"}
			run[obs[i].Name] = true
		}
		warm.leaveOut(t.Context(), map[string]plan.Service{"demo-web": s}, obs, run)
		n := 0
		for _, ok := range run {
			if ok {
				n++
			}
		}
		return n
	}
	if n := look("Up 2 hours"); n != 2 {
		t.Fatal(n)
	}
	w.codes["demo-web-r1-2"] = 503
	if n := look("Up 1 second"); n != 1 {
		t.Fatalf("%d copies get visitors though one has just restarted", n)
	}
	delete(w.codes, "demo-web-r1-2")
	if n := look("Up 5 seconds"); n != 2 {
		t.Fatal(n)
	}
	if n := look("Up 8 seconds"); n != 2 {
		t.Fatal("it is taken for restarted again")
	}
}
