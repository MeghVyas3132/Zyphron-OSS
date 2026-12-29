package watchdog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

type seen struct {
	agent, watch       time.Time
	hasAgent, hasWatch bool
}

func (s *seen) AgentLastSeen(context.Context) (time.Time, bool, error) {
	return s.agent, s.hasAgent, nil
}
func (s *seen) WatchLastSeen(context.Context) (time.Time, bool, error) {
	return s.watch, s.hasWatch, nil
}

type rig struct {
	w    *Watchdog
	s    *seen
	now  time.Time
	evs  []release.Event
	fail error
}

func newRig() *rig {
	r := &rig{s: &seen{}, now: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)}
	r.w = &Watchdog{Store: r.s, Now: func() time.Time { return r.now },
		Feed: func(_ context.Context, evs []release.Event) error { r.evs = append(r.evs, evs...); return r.fail }}
	return r
}

func (r *rig) tick(t *testing.T) []string {
	t.Helper()
	n := len(r.evs)
	if err := r.w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var k []string
	for _, e := range r.evs[n:] {
		k = append(k, e.Kind)
	}
	return k
}

func TestAgentSilentOpensAndResolves(t *testing.T) {
	r := newRig()
	r.s.agent, r.s.hasAgent = r.now, true
	r.tick(t)
	r.now = r.now.Add(2 * time.Minute)
	if got := r.tick(t); len(got) != 0 {
		t.Fatalf("2 min: %v", got)
	}
	r.now = r.now.Add(2 * time.Minute) // 4 min since the last report
	if got := r.tick(t); strings.Join(got, ",") != KindAgentSilent || !strings.Contains(r.evs[0].Message, "4m") {
		t.Fatalf("4 min: %v %+v", got, r.evs)
	}
	r.now = r.now.Add(time.Minute)
	if got := r.tick(t); len(got) != 0 {
		t.Fatalf("opened twice: %v", got)
	}
	r.s.agent = r.now
	if got := r.tick(t); strings.Join(got, ",") != KindAgentSilent+".resolved" {
		t.Fatalf("back: %v", got)
	}
	// An agent that never reported (a fresh install) is not silent yet.
	r2 := newRig()
	if got := r2.tick(t); len(got) != 0 {
		t.Fatalf("never reported: %v", got)
	}
}

func TestWatchSilentOnlyAfterFirstHeartbeat(t *testing.T) {
	r := newRig()
	r.s.agent, r.s.hasAgent = r.now, true
	r.now = r.now.Add(time.Hour)
	r.s.agent = r.now
	if got := r.tick(t); len(got) != 0 { // no watcher ever: nothing to miss
		t.Fatalf("no watcher: %v", got)
	}
	r.s.watch, r.s.hasWatch = r.now, true
	r.now = r.now.Add(6 * time.Minute)
	r.s.agent = r.now
	if got := r.tick(t); strings.Join(got, ",") != KindWatchSilent {
		t.Fatalf("6 min: %v", got)
	}
	r.s.watch = r.now
	if got := r.tick(t); strings.Join(got, ",") != KindWatchSilent+".resolved" {
		t.Fatalf("back: %v", got)
	}
}

// A server that restarts while something is silent neither reports it again nor
// leaves it open.
func TestRestartKeepsWhatIsOpen(t *testing.T) {
	r := newRig()
	r.w.Open = func(context.Context) ([]string, error) { return []string{KindAgentSilent, "host.disk_low"}, nil }
	r.s.agent, r.s.hasAgent = r.now.Add(-time.Hour), true
	if got := r.tick(t); len(got) != 0 {
		t.Fatalf("reported twice: %v", got)
	}
	r.s.agent = r.now
	if got := r.tick(t); strings.Join(got, ",") != KindAgentSilent+".resolved" {
		t.Fatalf("%v", got)
	}
}

// Whoever could not report while the server was off gets the whole time again.
func TestNobodyIsSilentAtAStart(t *testing.T) {
	r := newRig()
	r.s.agent, r.s.hasAgent, r.s.watch, r.s.hasWatch = r.now.Add(-time.Hour), true, r.now.Add(-time.Hour), true
	if got := r.tick(t); len(got) != 0 {
		t.Fatalf("at the start: %v", got)
	}
	r.now = r.now.Add(2 * time.Minute)
	r.s.watch = r.now
	r.tick(t)
	r.now = r.now.Add(2 * time.Minute)
	if got := r.tick(t); strings.Join(got, ",") != KindAgentSilent {
		t.Fatalf("still silent: %v", got)
	}
}

// What could not be stored is reported at the next tick.
func TestReportedAgainWhenNotStored(t *testing.T) {
	r := newRig()
	r.s.agent, r.s.hasAgent = r.now, true
	r.tick(t)
	r.now = r.now.Add(4 * time.Minute)
	r.fail = errors.New("disk full")
	if err := r.w.Tick(t.Context()); err == nil {
		t.Fatal("no error")
	}
	r.fail, r.evs = nil, nil
	if got := r.tick(t); strings.Join(got, ",") != KindAgentSilent {
		t.Fatalf("%v", got)
	}
}
