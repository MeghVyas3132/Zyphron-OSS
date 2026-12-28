package release

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// An unreadable state must not leave a service without routes for ever.
func TestUnreadableStateStartsAfresh(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(statePath(dir, "demo-web"), []byte(`{"service":"demo`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := loadState(dir, "demo-web")
	if err != nil {
		t.Fatal(err)
	}
	// Event ids count up from Seq, and the server drops ids it has seen.
	if st.Service != "demo-web" || st.Seq < 1_000_000 {
		t.Fatalf("state %+v", st)
	}
	if _, err := os.Stat(statePath(dir, "demo-web") + ".unreadable"); err != nil {
		t.Fatalf("the unreadable file was not kept: %v", err)
	}
}

// With a full disk no event can be queued. The rollback must happen all the
// same, and be reported, once, when there is room again.
func TestRollbackOnAFullDisk(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	full := true
	var queued []Event
	h.m.Outbox = func(evs []Event) error {
		if full {
			return errors.New("no space left on device")
		}
		queued = append(queued, evs...)
		return nil
	}
	h.met.set("r2", failing(500, 0.1))
	var w map[string]int
	for range 3 {
		var err error
		if w, _, err = h.m.Step(context.Background(), s); err == nil {
			t.Fatal("a full disk was not reported")
		}
	}
	if w["r1"] != 100 || w["r2"] != 0 {
		t.Fatalf("traffic stayed on the failing version: %v", w)
	}
	if st, err := loadState(h.dir, s.ID()); err != nil || st.Phase == PhaseRolledBack {
		t.Fatalf("the state was saved before its events were queued: %+v, %v", st, err)
	}
	full = false
	h.step(s)
	h.step(s)
	if len(queued) != 1 || queued[0].Kind != KindRolledBack {
		t.Fatalf("queued %+v", queued)
	}
	if st, err := loadState(h.dir, s.ID()); err != nil || st.Phase != PhaseRolledBack {
		t.Fatalf("the state was not saved afterwards: %+v, %v", st, err)
	}
}

// One failed request is noise, not a verdict: with 50 requests it is 2 %,
// over the 1 % limit, and used to roll a good release back.
func TestOneErrorDoesNotRollBack(t *testing.T) {
	p := plan.DefaultReleasePolicy()
	stable := metrics.Stats{Requests: 1000, P95: 50 * time.Millisecond}
	for _, n := range []int{1, 49, 50, 60, 99, 100, 150} {
		c := metrics.Stats{Requests: n, Errors5xx: 1, ErrorRate: 1 / float64(n), P95: 50 * time.Millisecond}
		if v := Judge(p, stable, c, time.Minute); v.Decision == Breach {
			t.Errorf("1 error in %d requests: %s", n, v.Reason)
		}
	}
	for _, n := range []int{50, 99, 100, 150} {
		c := metrics.Stats{Requests: n, Errors5xx: 3, ErrorRate: 3 / float64(n), P95: 50 * time.Millisecond}
		if v := Judge(p, stable, c, time.Minute); v.Decision != Breach {
			t.Errorf("3 errors in %d requests: %s", n, v.Decision)
		}
	}
}
