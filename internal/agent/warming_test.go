package agent

import (
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestANewCopyGetsNoVisitorsUntilItIsReady(t *testing.T) {
	s := webService(3)
	s.Candidate = nil
	w := newWard(t)
	first := w.add(s, 1)
	p := plan.Plan{Services: []plan.Service{s}, Routes: []plan.Route{route()}}
	warm := &warming{rt: w.rt, probe: w}
	want := func(when string, n int) {
		t.Helper()
		rs, err := effectiveRoutes(t.Context(), w.rt, p, map[string]map[string]int{"demo-web": {"r1": 100}}, warm)
		if err != nil || len(rs) != 1 || len(rs[0].Upstreams) != n {
			t.Fatalf("%s: %+v %v, want %d upstreams", when, rs, err, n)
		}
	}
	w.codes["demo-web-r1-1"] = 503
	want("the only copy serves whatever it answers", 1)
	w.codes["demo-web-r1-2"] = 503 // it accepts connections, but is not ready
	w.add(s, 2)
	w.add(s, 3)
	want("two joined, one is ready", 2)
	delete(w.codes, "demo-web-r1-2")
	want("both are ready", 3)
	w.codes["demo-web-r1-2"] = 503
	want("one bad answer later on takes nobody out", 3)

	// An agent that starts while every copy fails leaves none out.
	for _, n := range []string{"1", "2", "3"} {
		w.codes["demo-web-r1-"+n] = 500
	}
	warm = &warming{rt: w.rt, probe: w}
	want("all fail", 3)
	if err := w.rt.Remove(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	want("one is gone", 2)
}
