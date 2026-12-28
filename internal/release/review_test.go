package release

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Tests for the Phase 1a whole-branch review findings.

func TestPolicyChangeMidCanaryIsPinned(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	for range 2 {
		h.clock.Advance(s.Release.StepHold.D())
		h.step(s)
	}
	eq(t, h.step(s), map[string]int{"r1": 50, "r2": 50})
	// The owner changes the policy and the strategy while the release runs.
	pol := *s.Release
	pol.CanarySteps = []int{50, 100}
	s.Release, s.Strategy = &pol, plan.StrategyBlueGreen
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r2": 100})
	h.clock.Advance(s.Release.Watch.D())
	eq(t, h.step(s), map[string]int{"r2": 100})
	if !h.has(KindPromoted) {
		t.Fatalf("events: %v", h.kinds())
	}
	// A fresh machine (agent restart) uses the pinned policy too.
	h.m = h.machine()
	eq(t, h.step(s), map[string]int{"r2": 100})
	_ = time.Second
}

// fakeProber answers HTTP probes per release id found in the upstream name.
type fakeProber struct {
	status map[string]int
	bodies map[string]string // by release: what ProbeBody answers
	paths  []string
	whoami int // what the new server's /v1/whoami answers (0: 200)
}

func (f *fakeProber) ProbeBody(ctx context.Context, upstream, path string) (int, string, error) {
	code, err := f.Probe(ctx, upstream, path)
	for rel, b := range f.bodies {
		if strings.Contains(upstream, "-"+rel+"-") {
			return code, b, err
		}
	}
	return code, "", err
}

func (f *fakeProber) Probe(_ context.Context, upstream, path string) (int, error) {
	f.paths = append(f.paths, path)
	for rel, code := range f.status {
		if strings.Contains(upstream, "-"+rel+"-") {
			if code == 0 {
				return 0, errors.New("connection refused")
			}
			return code, nil
		}
	}
	return 200, nil
}

func TestReadinessNeedsHTTPHealth(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	pr := &fakeProber{status: map[string]int{"r2": 0}}
	h.m.Probe = pr
	for range 10 { // running, but not yet listening: never gets traffic
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	pr.status["r2"] = 502
	for range 5 {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	pr.status["r2"] = 404 // any non-5xx answer is ready (default path "/")
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	if pr.paths[len(pr.paths)-1] != "/" {
		t.Fatalf("probed %v", pr.paths)
	}
	h2, s2 := deployed(t, plan.StrategyBlueGreen, 1)
	pr2 := &fakeProber{status: map[string]int{}}
	h2.m.Probe = pr2
	s2.HealthPath = "/healthz"
	h2.until(s2, KindStep)
	if pr2.paths[0] != "/healthz" {
		t.Fatalf("probed %v", pr2.paths)
	}
}

func TestWorkersAreNotProbed(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	s.Port = 0
	pr := &fakeProber{status: map[string]int{"r2": 0}}
	h.m.Probe = pr
	h.until(s, KindStep)
	if len(pr.paths) != 0 {
		t.Fatalf("probed a worker: %v", pr.paths)
	}
}

func TestStableRecoveryIsReported(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	obs, _ := h.rt.List(context.Background())
	for _, o := range obs {
		if o.Labels[LabelRelease] == "r1" {
			h.rt.Kill(o.ID)
		}
	}
	h.rt.Unhealthy("web:1")
	h.step(s)
	h.step(s)
	h.rt.Recover("web:1")
	h.step(s)
	h.step(s)
	if h.count(KindStableUnhealthy) != 1 || h.count(KindStableRecovered) != 1 {
		t.Fatalf("incident opened %d, resolved %d: %v", h.count(KindStableUnhealthy), h.count(KindStableRecovered), h.kinds())
	}
}

func TestManualPromoteWaitsForReadiness(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.rt.Unhealthy("web:2")
	eq(t, h.step(s), map[string]int{"r1": 100})
	s.Action, s.ActionRevision = plan.ActionPause, 1
	eq(t, h.step(s), map[string]int{"r1": 100})
	s.Action, s.ActionRevision = plan.ActionPromote, 2
	for range 10 {
		eq(t, h.step(s), map[string]int{"r1": 100}) // never to a version that is not ready
	}
	if h.has(KindPromoted) {
		t.Fatalf("promoted an unready candidate: %v", h.kinds())
	}
	h.rt.Recover("web:2")
	eq(t, h.until(s, KindPromoted), map[string]int{"r2": 100}) // the owner's promote is kept, not lost
	if e := h.event(KindPromoted); !strings.Contains(e.Message, "manual") {
		t.Fatalf("promote event: %+v", e)
	}
}

func TestManualPromoteRollingKeepsStableUntilReady(t *testing.T) {
	h, s := deployed(t, plan.StrategyRolling, 3)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep) // replica 1 of 3 on r2
	h.step(s)            // stable replica 1 stopped
	h.rt.Unhealthy("web:2")
	s.Action, s.ActionRevision = plan.ActionPromote, 1
	for range 5 {
		w := h.step(s)
		if w["r1"] == 0 || h.running("r1") < 2 {
			t.Fatalf("stable lost traffic or replicas before the candidate was ready: %v, r1 running %d", w, h.running("r1"))
		}
	}
	h.rt.Recover("web:2")
	eq(t, h.until(s, KindPromoted), map[string]int{"r2": 100})
	if h.running("r2") != 3 {
		t.Fatalf("r2 running %d", h.running("r2"))
	}
}

func TestRollbackWaitsForStableReplicas(t *testing.T) {
	h, s := deployed(t, plan.StrategyRolling, 3)
	h.met.set("r2", healthy(500))
	for i := 0; i < 300 && h.running("r1") > 0; i++ {
		h.step(s)
		h.clock.Advance(time.Second)
	}
	eq(t, h.step(s), map[string]int{"r2": 100}) // watching; stable fully stopped
	// The watch breaches while stable takes a while to boot again.
	h.rt.Unhealthy("web:1")
	h.met.set("r2", failing(500, 0.2))
	for range 5 {
		eq(t, h.step(s), map[string]int{"r2": 100})
		if h.running("r2") != 3 {
			t.Fatal("candidate stopped before stable could serve")
		}
	}
	if !h.has(KindRolledBack) {
		t.Fatalf("events: %v", h.kinds())
	}
	h.rt.Recover("web:1")
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r2") != 3 {
		t.Fatal("candidate stopped in the pass that moved traffic off it")
	}
	h.clock.Advance(6 * time.Second) // past the drain
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r2") != 0 || h.running("r1") != 3 {
		t.Fatalf("after switch-back: r1 %d r2 %d", h.running("r1"), h.running("r2"))
	}
}

// promotedCanary walks r2 to promoted over r1 (r1 then stopped).
func promotedCanary(t *testing.T) (*harness, plan.Service) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.met.set("r3", healthy(500))
	h.until(s, KindStep)
	for i := 0; i < 20 && !h.has(KindPromoted); i++ {
		h.clock.Advance(s.Release.Watch.D())
		h.step(s)
	}
	eq(t, h.step(s), map[string]int{"r2": 100})
	if h.running("r1") != 1 {
		t.Fatal("r1 stopped before in-flight requests drained")
	}
	h.clock.Advance(6 * time.Second) // past the drain
	eq(t, h.step(s), map[string]int{"r2": 100})
	if h.running("r1") != 0 || !h.has(KindPromoted) {
		t.Fatalf("setup: r1 running %d, events %v", h.running("r1"), h.kinds())
	}
	return h, s
}

func TestSupersedeAfterAgentPromotedKeepsServing(t *testing.T) {
	h, s := promotedCanary(t)
	// The server never heard of the promotion and the owner deploys r3 (or rolls
	// back): its plan still says stable is r1.
	s.Candidate = ver("r3", "web:3")
	for i := 0; i < 50 && !h.has(KindStep+"r3"); i++ {
		w := h.step(s)
		if w["r2"] == 0 && w["r3"] == 0 {
			t.Fatalf("traffic left what serves (r2) before r3 took over: %v", w)
		}
		if h.exists("r2") == 0 {
			t.Fatal("the serving version was removed")
		}
		if w["r3"] > 0 {
			break
		}
	}
	eq(t, h.step(s), map[string]int{"r2": 95, "r3": 5}) // r3 is judged against what actually serves
}

func TestDroppedReleaseAfterAgentPromotedSwitchesWhenStableReady(t *testing.T) {
	h, s := promotedCanary(t)
	h.rt.Unhealthy("web:1")
	s.Candidate = nil // the server dropped r2; its plan says r1
	for range 5 {
		eq(t, h.step(s), map[string]int{"r2": 100})
	}
	h.rt.Recover("web:1")
	eq(t, h.step(s), map[string]int{"r1": 100})
}

func TestSlowPullDoesNotBlockStep(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.m.InlineWait = 20 * time.Millisecond
	unblock := h.rt.BlockPull("web:2")
	s.Candidate = ver("r2", "web:2")
	for range 3 {
		start := time.Now()
		eq(t, h.step(s), map[string]int{"r1": 100})
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Step waited %s for a pull", d)
		}
	}
	// Another service on the same machine moves on meanwhile.
	other := svc(plan.StrategyBlueGreen, 1)
	other.Name = "api"
	eq(t, h.step(other), map[string]int{"r1": 100})
	unblock()
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
}

// A release dropped while it waited for stable leaves no incident open.
func TestStableIncidentEndsWithTheRelease(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	obs, _ := h.rt.List(context.Background())
	for _, o := range obs {
		if o.Labels[LabelRelease] == "r1" {
			h.rt.Kill(o.ID)
		}
	}
	h.rt.Unhealthy("web:1")
	h.step(s)
	h.step(s)
	s.Candidate = nil
	h.step(s)
	h.step(s)
	if h.count(KindStableUnhealthy) != 1 || h.count(KindStableRecovered) != 1 {
		t.Fatalf("incident opened %d, ended %d: %v", h.count(KindStableUnhealthy), h.count(KindStableRecovered), h.kinds())
	}
}

// Deploying again (or rolling back) while a release that has the traffic is
// still being watched: it serves until stable has taken over, and runs on until
// the proxy has stopped sending it requests.
func TestReplacedReleaseLeavesAfterItsTraffic(t *testing.T) {
	for _, strategy := range []string{plan.StrategyBlueGreen, plan.StrategyRolling, plan.StrategyCanary} {
		t.Run(strategy, func(t *testing.T) {
			h, s := deployed(t, strategy, 2)
			h.met.set("r2", healthy(500))
			for i := 0; i < 100 && h.m.states[s.ID()].Phase != PhaseWatching; i++ {
				h.step(s)
				h.clock.Advance(10 * time.Second)
			}
			eq(t, h.step(s), map[string]int{"r2": 100})

			h.rt.Unhealthy("web:1") // stable cannot take it back yet
			h.rt.Unhealthy("web:3")
			s.Candidate = ver("r3", "web:3")
			for range 3 {
				eq(t, h.step(s), map[string]int{"r2": 100})
				if h.running("r2") != 2 {
					t.Fatal("the serving release was stopped")
				}
				h.clock.Advance(time.Second)
			}
			h.rt.Recover("web:1")
			eq(t, h.step(s), map[string]int{"r1": 100})
			if h.running("r2") != 2 {
				t.Fatal("stopped in the pass that moved its traffic")
			}
			h.clock.Advance(6 * time.Second)
			h.step(s)
			if h.exists("r2") != 0 {
				t.Fatal("the replaced release was kept after its drain")
			}
			h.rt.Recover("web:3")
			for i := 0; i < 5; i++ {
				h.step(s)
			}
			if h.step(s)["r3"] == 0 {
				t.Fatal("the new release never got traffic")
			}
		})
	}
}

// The server drops a release that has the traffic.
func TestDroppedReleaseServesUntilStableIsReady(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	h.rt.Unhealthy("web:1")
	s.Candidate = nil
	eq(t, h.step(s), map[string]int{"r2": 100})
	h.rt.Recover("web:1")
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r2") != 1 {
		t.Fatal("stopped in the pass that moved its traffic")
	}
	h.clock.Advance(6 * time.Second)
	h.step(s)
	if h.running("r2") != 0 {
		t.Fatal("still running after its drain")
	}
}
