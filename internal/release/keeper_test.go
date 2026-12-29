package release

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// polls fakes the agent's long-polls: by is the release that answers them.
type polls struct {
	ok bool
	by string // "" with ok: the new release
}

func (p *polls) polledBy(release string, _ time.Time) bool {
	return p.ok && (p.by == "" || p.by == release)
}

// selfDeployed is Zyphron's own server with r1 serving and r2 to release.
func selfDeployed(t *testing.T, pr *fakeProber, pl *polls) (*harness, plan.Service) {
	t.Helper()
	h := newHarness(t)
	h.m.Probe = pr
	h.m.Keeper = &Keeper{Timeout: time.Minute, PolledBy: pl.polledBy,
		Whoami: func(_ context.Context, upstream string) (int, error) {
			if strings.Contains(upstream, "-r2-") && pr.whoami != 0 {
				return pr.whoami, nil
			}
			return 200, nil
		}}
	s := plan.Service{Project: "zyphron", Name: "server", Port: 7800, HealthPath: "/healthz", SelfDeploy: true,
		Strategy: plan.StrategyBlueGreen, Stable: ver("r1", "zyphron:1"), Release: policy()}
	eq(t, h.step(s), map[string]int{"r1": 100})
	h.met.set("r1", healthy(1000))
	s.Candidate = ver("r2", "zyphron:2")
	return h, s
}

func TestKeeperRevertsWhenNewServerCannotReachDB(t *testing.T) {
	pr := &fakeProber{status: map[string]int{"r2": 503},
		bodies: map[string]string{"r2": `{"db":"dial tcp: lookup nowhere: no such host","ok":false}` + "\n"}}
	h, s := selfDeployed(t, pr, &polls{ok: true})
	for i := 0; i < 5; i++ {
		eq(t, h.step(s), map[string]int{"r1": 100}) // never switched
	}
	h.clock.Advance(61 * time.Second)
	eq(t, h.until(s, KindFailed), map[string]int{"r1": 100})
	// The email names what the new server said: its database error.
	if ev := h.event(KindFailed); !strings.Contains(ev.Message, "503") || !strings.Contains(ev.Message, "/healthz") ||
		!strings.Contains(ev.Message, "lookup nowhere: no such host") {
		t.Fatalf("failure %q", ev.Message)
	}
	if h.running("r1") != 1 || h.running("r2") != 0 || h.exists("r2") != 1 {
		t.Fatalf("r1 running %d, r2 running %d exists %d", h.running("r1"), h.running("r2"), h.exists("r2"))
	}
}

func TestKeeperKeepsOldUntilChecksPass(t *testing.T) {
	// Ready (not 5xx) but /healthz is not 200: no switch, then a failure.
	pr := &fakeProber{status: map[string]int{"r2": 404}}
	h, s := selfDeployed(t, pr, &polls{ok: true})
	for i := 0; i < 5; i++ {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	if h.has(KindStep) {
		t.Fatalf("switched before the checks passed: %v", h.kinds())
	}
	pr.status["r2"] = 200
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	if h.running("r1") != 1 {
		t.Fatal("previous server not kept warm")
	}
}

func TestKeeperRevertsWhenTheAgentCannotPollThroughIt(t *testing.T) {
	pl := &polls{}
	h, s := selfDeployed(t, &fakeProber{}, pl)
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	h.clock.Advance(30 * time.Second)
	eq(t, h.step(s), map[string]int{"r2": 100})
	h.clock.Advance(31 * time.Second)
	eq(t, h.until(s, KindRolledBack), map[string]int{"r1": 100})
	if ev := h.event(KindRolledBack); !strings.Contains(ev.Message, "long-poll") {
		t.Fatalf("rollback %q", ev.Message)
	}
	h.clock.Advance(6 * time.Second) // past the drain
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.exists("r2") != 1 || h.running("r2") != 0 {
		t.Fatal("the failed server should be stopped and kept")
	}
}

func TestKeeperPromotesWhenAllChecksPass(t *testing.T) {
	pl := &polls{}
	h, s := selfDeployed(t, &fakeProber{}, pl)
	h.met.set("r2", healthy(500))
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	pl.ok = true
	h.clock.Advance(s.Release.Watch.D() + time.Second)
	eq(t, h.until(s, KindPromoted), map[string]int{"r2": 100})
	if h.has(KindRolledBack) {
		t.Fatalf("events %v", h.kinds())
	}
}

// A poll the old server answered (Caddy did not have the new weights yet)
// proves nothing about the new one.
func TestKeeperIgnoresPollsTheOldServerAnswered(t *testing.T) {
	pl := &polls{ok: true, by: "r1"}
	h, s := selfDeployed(t, &fakeProber{}, pl)
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	h.clock.Advance(61 * time.Second)
	eq(t, h.until(s, KindRolledBack), map[string]int{"r1": 100})
	if h.has(KindPromoted) {
		t.Fatalf("promoted on the old server's poll: %v", h.kinds())
	}
}

// Without a readiness probe the keeper cannot see the new server's health:
// it must not take that as healthy.
func TestKeeperNeedsAProbe(t *testing.T) {
	h, s := selfDeployed(t, &fakeProber{}, &polls{ok: true})
	h.m.Probe = nil
	for i := 0; i < 5; i++ {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	h.clock.Advance(61 * time.Second)
	h.until(s, KindFailed)
	if e := h.event(KindFailed); !strings.Contains(e.Message, "probe") {
		t.Fatalf("failure %q", e.Message)
	}
}

// A new server on an empty or wrong database answers /healthz but refuses the
// agent's token: no switch, and the failure says so.
func TestKeeperNeedsWhoamiBeforeSwitch(t *testing.T) {
	pr := &fakeProber{whoami: 401}
	h, s := selfDeployed(t, pr, &polls{ok: true})
	for i := 0; i < 5; i++ {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	h.clock.Advance(61 * time.Second)
	eq(t, h.until(s, KindFailed), map[string]int{"r1": 100})
	if e := h.event(KindFailed); !strings.Contains(e.Message, "/v1/whoami") || !strings.Contains(e.Message, "401") {
		t.Fatalf("failure %q", e.Message)
	}
}

// The switch has its own minute: a server that took most of the first one to
// get ready is not taken for one the agent cannot poll through.
func TestKeeperGivesTheSwitchItsOwnMinute(t *testing.T) {
	pr := &fakeProber{status: map[string]int{"r2": 503}}
	pl := &polls{}
	h, s := selfDeployed(t, pr, pl)
	eq(t, h.step(s), map[string]int{"r1": 100})
	h.clock.Advance(50 * time.Second)
	pr.status["r2"] = 200
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	h.clock.Advance(59 * time.Second)
	eq(t, h.step(s), map[string]int{"r2": 100})
	h.clock.Advance(2 * time.Second)
	eq(t, h.until(s, KindRolledBack), map[string]int{"r1": 100})
}

// The minute to get ready begins with the new server's container, not while
// its image is still being pulled.
func TestKeeperDoesNotCountThePull(t *testing.T) {
	h, s := selfDeployed(t, &fakeProber{}, &polls{ok: true})
	h.m.InlineWait = 10 * time.Millisecond
	pulled := h.rt.BlockPull("zyphron:2")
	eq(t, h.step(s), map[string]int{"r1": 100})
	h.clock.Advance(2 * time.Minute)
	eq(t, h.step(s), map[string]int{"r1": 100})
	pulled()
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	if h.has(KindFailed) {
		t.Fatalf("events %v", h.kinds())
	}
}

// Neither a pause nor time in which the agent was away uses the minute up.
func TestKeeperCountsOnlyTimeItWasAtWork(t *testing.T) {
	for _, phase := range []string{PhaseStarting, PhaseWatching} {
		for _, paused := range []bool{true, false} {
			pr, pl := &fakeProber{status: map[string]int{}}, &polls{}
			h, s := selfDeployed(t, pr, pl)
			want := map[string]int{"r2": 100}
			if phase == PhaseStarting {
				pr.status["r2"] = 503
				want = map[string]int{"r1": 100}
				h.step(s)
			} else {
				h.until(s, KindStep)
			}
			if paused {
				s.Action, s.ActionRevision = plan.ActionPause, 1
				h.step(s)
			}
			h.clock.Advance(time.Hour)
			if paused {
				s.Action, s.ActionRevision = plan.ActionResume, 2
			} else {
				keeper := h.m.Keeper
				h.m = h.machine()
				h.m.Probe, h.m.Keeper = pr, keeper
			}
			eq(t, h.step(s), want)
			h.clock.Advance(30 * time.Second)
			eq(t, h.step(s), want)
			if h.has(KindFailed) || h.has(KindRolledBack) {
				t.Fatalf("%s, paused %v: events %v", phase, paused, h.kinds())
			}
			h.clock.Advance(31 * time.Second)
			h.step(s)
			if !h.has(KindFailed) && !h.has(KindRolledBack) {
				t.Fatalf("%s, paused %v: it waits for ever", phase, paused)
			}
		}
	}
}
