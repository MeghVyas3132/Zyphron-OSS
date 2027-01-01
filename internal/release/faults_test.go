package release

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// slowStop is a runtime whose containers of image take until free is closed
// to stop (a worker that finishes its job first).
type slowStop struct {
	*runtime.Fake
	image string
	free  chan struct{}
}

func (r *slowStop) Stop(ctx context.Context, id string, d time.Duration) error {
	if o, ok := r.Get(id); ok && o.Image == r.image {
		select {
		case <-r.free:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.Fake.Stop(ctx, id, d)
}

// slow makes the containers of image slow to stop until the returned func is called.
func (h *harness) slow(image string) (free func()) {
	ch := make(chan struct{})
	h.m.RT, h.m.InlineWait = &slowStop{Fake: h.rt, image: image, free: ch}, 10*time.Millisecond
	return func() { close(ch) }
}

// crash stops release's copies the way a crash does, not asked by the agent.
func (h *harness) crash(release string) {
	obs, _ := h.rt.List(context.Background())
	for _, o := range obs {
		if o.Labels[LabelRelease] == release {
			_ = h.rt.Stop(context.Background(), o.ID, 0)
		}
	}
}

// The memory the plan allows after a raise reaches the copies that run, in place.
func TestRaisedMemoryReachesRunningCopies(t *testing.T) {
	h := newHarness(t)
	s := svc(plan.StrategyBlueGreen, 2)
	s.Stable.Container.MemoryMB = 256
	h.step(s)
	memory := func() (mb []int) {
		obs, _ := h.rt.List(context.Background())
		for _, o := range obs {
			in, _ := h.rt.Inspect(context.Background(), o.ID)
			mb = append(mb, in.MemoryMB)
		}
		return mb
	}
	raised := *s.Stable
	raised.Container.MemoryMB = 384
	s.Stable = &raised
	h.step(s)
	if got := memory(); !slices.Equal(got, []int{384, 384}) {
		t.Fatalf("memory %v after the raise", got)
	}
	calls := len(h.rt.Calls)
	h.step(s)
	lowered := raised
	lowered.Container.MemoryMB = 128
	s.Stable = &lowered
	h.step(s) // the kernel would kill what uses more: a lower limit waits for a release
	if got := memory(); len(h.rt.Calls) != calls || !slices.Equal(got, []int{384, 384}) || h.running("r1") != 2 {
		t.Fatalf("memory %v, calls %v", got, h.rt.Calls[calls:])
	}
	// During a release too, whose stable version is pinned.
	s.Stable = &raised
	s.Candidate = ver("r2", "web:2")
	s.Candidate.Container.MemoryMB = 384
	h.until(s, KindStep)
	stable, cand := raised, *s.Candidate
	stable.Container.MemoryMB, cand.Container.MemoryMB = 576, 576
	s.Stable, s.Candidate = &stable, &cand
	h.step(s)
	if got := memory(); !slices.Equal(got, []int{576, 576, 576, 576}) {
		t.Fatalf("memory %v after a raise during a release", got)
	}
}

// A new version whose containers stop after it was ready is no success: the
// quiet site it no longer serves counts no failed request.
func TestDeadCandidateIsRolledBack(t *testing.T) {
	for _, strategy := range []string{plan.StrategyBlueGreen, plan.StrategyCanary, plan.StrategyRolling} {
		t.Run(strategy, func(t *testing.T) {
			n := 1
			if strategy == plan.StrategyRolling {
				n = 3
			}
			h, s := deployed(t, strategy, n)
			h.m.Probe = &fakeProber{}
			h.until(s, KindStep)
			h.rt.FailStart("web:2")
			h.crash("r2")
			for range 200 {
				_, ev, _ := h.m.Step(context.Background(), s) // starting it again fails
				h.all = append(h.all, ev...)
				h.clock.Advance(30 * time.Second)
			}
			if h.has(KindPromoted) || !h.has(KindRolledBack) || h.running("r1") != n {
				t.Fatalf("r1 running %d, events %v", h.running("r1"), h.kinds())
			}
			if e := h.event(KindRolledBack); !strings.Contains(e.Message, "stopped") {
				t.Fatalf("reason %q", e.Message)
			}
			eq(t, h.step(s), map[string]int{"r1": 100})
		})
	}
}

// A copy that is back and healthy in time is no reason to roll back.
func TestACopyThatIsBackInTimeIsNoRollback(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.until(s, KindStep)
	h.crash("r2")
	h.step(s)
	h.step(s)
	_ = h.rt.Start(context.Background(), h.id("r2", 1))
	h.step(s)
	h.clock.Advance(s.Release.Watch.D())
	h.until(s, KindPromoted)
	if h.has(KindRolledBack) {
		t.Fatalf("events %v", h.kinds())
	}
}

// When both versions are down the release did not break it: nothing is
// decided, and both are started again.
func TestBothVersionsDownDecidesNothing(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.until(s, KindStep)
	h.rt.Unhealthy("web:1")
	h.rt.Unhealthy("web:2")
	h.crash("r1")
	h.crash("r2")
	for range 10 {
		eq(t, h.step(s), map[string]int{"r2": 100})
	}
	if h.has(KindRolledBack) || h.running("r1") != 1 || h.running("r2") != 1 {
		t.Fatalf("r1 %d r2 %d, events %v", h.running("r1"), h.running("r2"), h.kinds())
	}
}

// One copy of several that never comes back: not promoted as it is, and not
// watched for ever either.
func TestNotPromotedWithACopyMissing(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 2)
	pr := &downCopy{}
	h.m.Probe = pr
	h.until(s, KindStep)
	pr.name = "demo-web-r2-2"
	h.met.set("r2", healthy(500))
	h.clock.Advance(s.Release.Watch.D())
	for range 5 {
		eq(t, h.step(s), map[string]int{"r2": 100})
	}
	if h.has(KindPromoted) {
		t.Fatal("promoted with a copy that does not answer")
	}
	h.clock.Advance(s.Release.ReadyTimeout.D())
	eq(t, h.until(s, KindRolledBack), map[string]int{"r1": 100})
}

// downCopy answers for every copy but name.
type downCopy struct{ name string }

func (d *downCopy) Probe(_ context.Context, upstream, _ string) (int, error) {
	if d.name != "" && strings.HasPrefix(upstream, d.name+":") {
		return 503, nil
	}
	return 200, nil
}

// The release command can take minutes: the version is looked at again before
// it gets visitors.
func TestCandidateThatDiedDuringTheReleaseCommand(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.jobs.wait = make(chan struct{})
	for range 5 {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	h.rt.Unhealthy("web:2")
	close(h.jobs.wait)
	for range 20 {
		eq(t, h.step(s), map[string]int{"r1": 100})
		time.Sleep(time.Millisecond)
	}
	h.rt.Recover("web:2")
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	if len(h.jobs.jobs) != 1 {
		t.Fatalf("the release command ran %d times", len(h.jobs.jobs))
	}
}

// Time in which the agent was away is not time it watched.
func TestTheWatchStartsAgainAfterTheAgentWasAway(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	pr := &fakeProber{}
	h.m.Probe = pr
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	h.clock.Advance(time.Hour)
	h.m = h.machine()
	pr.status = map[string]int{"r2": 500}
	h.m.Probe = pr
	h.step(s)
	if h.has(KindPromoted) {
		t.Fatal("promoted a version nobody has watched")
	}
	eq(t, h.until(s, KindRolledBack), map[string]int{"r1": 100})

	h, s = deployed(t, plan.StrategyBlueGreen, 1)
	h.until(s, KindStep)
	h.clock.Advance(time.Hour)
	h.m = h.machine()
	h.step(s)
	h.clock.Advance(s.Release.Watch.D() - time.Second)
	h.step(s)
	if h.has(KindPromoted) {
		t.Fatal("promoted after less than the watch")
	}
	h.clock.Advance(time.Second)
	eq(t, h.until(s, KindPromoted), map[string]int{"r2": 100})
}

// A service that is recreated never runs twice, however long a version takes
// to stop.
func TestRecreateNeverRunsTwo(t *testing.T) {
	alone := func(t *testing.T, h *harness, s plan.Service, steps int) {
		t.Helper()
		for range steps {
			h.step(s)
			if a, b, c := h.running("r1"), h.running("r2"), h.running("r3"); a+b+c > 1 {
				t.Fatalf("r1 %d, r2 %d, r3 %d run at the same time", a, b, c)
			}
		}
	}
	worker := func(t *testing.T) (*harness, plan.Service) {
		h, s := deployed(t, plan.StrategyRecreate, 1)
		s.Port = 0
		return h, s
	}
	t.Run("the old version stops slowly", func(t *testing.T) {
		h, s := worker(t)
		free := h.slow("web:1")
		alone(t, h, s, 3)
		h.clock.Advance(s.Release.ReadyTimeout.D() - time.Second)
		free()
		h.clock.Advance(2 * time.Second) // the new version has its own time to get ready
		time.Sleep(20 * time.Millisecond)
		alone(t, h, s, 10)
		if !h.has(KindPromoted) || h.running("r2") != 1 {
			t.Fatalf("events %v", h.kinds())
		}
	})
	t.Run("a replaced release stops slowly", func(t *testing.T) {
		h, s := worker(t)
		h.rt.Unhealthy("web:2")
		h.step(s)
		free := h.slow("web:2")
		s.Candidate = ver("r3", "web:3")
		alone(t, h, s, 3)
		free()
		time.Sleep(20 * time.Millisecond)
		alone(t, h, s, 10)
		if h.running("r3") != 1 {
			t.Fatalf("events %v", h.kinds())
		}
	})
	t.Run("the new version never gets ready", func(t *testing.T) {
		h, s := worker(t)
		h.rt.Unhealthy("web:2")
		h.step(s)
		free := h.slow("web:2")
		h.clock.Advance(s.Release.ReadyTimeout.D() + time.Second)
		alone(t, h, s, 3)
		free()
		time.Sleep(20 * time.Millisecond)
		alone(t, h, s, 3)
		if !h.has(KindFailed) || h.running("r1") != 1 {
			t.Fatalf("r1 running %d, events %v", h.running("r1"), h.kinds())
		}
	})
	t.Run("paused while the old version stops", func(t *testing.T) {
		h, s := worker(t)
		free := h.slow("web:1")
		alone(t, h, s, 1)
		s.Action, s.ActionRevision = plan.ActionPause, 1
		alone(t, h, s, 3)
		free()
		time.Sleep(20 * time.Millisecond)
		alone(t, h, s, 3)
		if h.running("r1") != 1 {
			t.Fatal("nothing runs while the release is paused")
		}
	})
	t.Run("the server drops the release", func(t *testing.T) {
		h, s := worker(t)
		h.rt.Unhealthy("web:2")
		h.step(s)
		free := h.slow("web:2")
		s.Candidate = nil
		alone(t, h, s, 3)
		free()
		time.Sleep(20 * time.Millisecond)
		alone(t, h, s, 3)
		if h.running("r1") != 1 {
			t.Fatal("the old version does not run again")
		}
	})
}

// Caddy learns the new shares after the pass that decides them: the first old
// copy stops later, like the others.
func TestRollingStopsAnOldCopyAfterItsTraffic(t *testing.T) {
	h, s := deployed(t, plan.StrategyRolling, 3)
	eq(t, h.until(s, KindStep), map[string]int{"r1": 2, "r2": 1})
	if h.running("r1") != 3 {
		t.Fatal("stopped in the pass that moved its traffic")
	}
	h.clock.Advance(time.Second)
	h.step(s)
	if h.running("r1") != 3 {
		t.Fatal("stopped before its requests had time to finish")
	}
	h.clock.Advance(5 * time.Second)
	h.step(s)
	if h.running("r1") != 2 {
		t.Fatalf("r1 running %d", h.running("r1"))
	}
}

// A command that ended while the owner had paused the release did not time out.
func TestReleaseCommandThatEndedDuringAPause(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.jobs.wait = make(chan struct{})
	for range 5 {
		h.step(s)
	}
	s.Action, s.ActionRevision = plan.ActionPause, 1
	h.step(s)
	close(h.jobs.wait)
	time.Sleep(20 * time.Millisecond)
	h.clock.Advance(time.Hour)
	s.Action, s.ActionRevision = plan.ActionResume, 2
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	if h.has(KindFailed) {
		t.Fatal(h.event(KindFailed).Message)
	}
}

// A release command that outlived the agent is stopped before the release
// ends, and before another one starts.
func TestReleaseCommandThatOutlivedTheAgent(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.jobs.wait = make(chan struct{})
	defer close(h.jobs.wait)
	for range 5 {
		h.step(s)
	}
	job := h.jobs.first(t)
	labels := map[string]string{runtime.LabelJob: "true"}
	for k, v := range job.Labels {
		labels[k] = v
	}
	id := h.rt.Add(runtime.Observed{Name: "eager_morse", Image: "migrator", Labels: labels, Running: true})
	other := h.rt.Add(runtime.Observed{Name: "backup", Image: "restic", Labels: map[string]string{runtime.LabelJob: "true"}, Running: true})
	h.step(s)
	if _, ok := h.rt.Get(id); !ok {
		t.Fatal("removed a command this agent runs")
	}

	h.m = h.machine() // the agent restarted
	free := h.slow("migrator")
	for range 3 {
		h.step(s)
	}
	if h.has(KindFailed) {
		t.Fatal("the release ended while its command still ran")
	}
	free()
	time.Sleep(20 * time.Millisecond)
	eq(t, h.until(s, KindFailed), map[string]int{"r1": 100})
	if _, ok := h.rt.Get(id); ok {
		t.Fatal("the command's container was left behind")
	}
	if _, ok := h.rt.Get(other); !ok {
		t.Fatal("removed a job that is not a release command")
	}
}

// Deleting a service ends its release command.
func TestReleaseCommandOfADeletedService(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.jobs.block = true
	for range 5 {
		h.step(s)
	}
	if err := h.m.Forget(nil); err != nil {
		t.Fatal(err)
	}
	waitCancels(t, h.jobs, 1)
}

func TestReleaseCommandHasTheServicesLimits(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	s.Candidate.Container.MemoryMB, s.Candidate.Container.CPUs = 256, 0.5
	h.jobs.code = 137
	h.until(s, KindFailed)
	if j := h.jobs.first(t); j.MemoryMB != 256 || j.CPUs != 0.5 {
		t.Fatalf("job %+v", j)
	}
	if e := h.event(KindFailed); !strings.Contains(e.Message, "256 MB") {
		t.Fatalf("no hint at the memory: %q", e.Message)
	}
}

// What failed is stopped after its drain and kept until the next release: its
// logs say why.
func TestFailedVersionIsKeptToLookAt(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	h.met.set("r2", failing(500, 0.1))
	h.until(s, KindRolledBack)
	s.Candidate = nil // the server has heard
	h.step(s)
	if h.running("r2") != 1 {
		t.Fatal("stopped before its requests had time to finish")
	}
	h.clock.Advance(6 * time.Second)
	for range 3 {
		h.step(s)
		h.clock.Advance(time.Hour)
	}
	if h.exists("r2") != 1 || h.running("r2") != 0 {
		t.Fatalf("r2: %d exist, %d run", h.exists("r2"), h.running("r2"))
	}
	h.m = h.machine()
	h.step(s)
	if h.exists("r2") != 1 {
		t.Fatal("forgotten when the agent restarted")
	}
	s.Candidate = ver("r3", "web:3")
	h.step(s)
	if h.exists("r2") != 0 || h.exists("r1") != 1 {
		t.Fatalf("r1 %d, r2 %d exist during the next release", h.exists("r1"), h.exists("r2"))
	}
}

// The plan without the failed release can come before stable has taken over.
func TestFailedVersionServesUntilStableIsReady(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.until(s, KindStep)
	h.rt.Unhealthy("web:1")
	h.met.set("r2", failing(500, 0.2))
	eq(t, h.until(s, KindRolledBack), map[string]int{"r2": 100})
	s.Candidate = nil
	eq(t, h.step(s), map[string]int{"r2": 100})
	h.rt.Recover("web:1")
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r2") != 1 {
		t.Fatal("stopped in the pass that moved its traffic")
	}
	h.clock.Advance(6 * time.Second)
	h.step(s)
	h.step(s)
	if h.running("r2") != 0 || h.exists("r2") != 1 {
		t.Fatalf("r2: %d exist, %d run", h.exists("r2"), h.running("r2"))
	}
}

func (h *harness) id(release string, n int) string {
	obs, _ := h.rt.List(context.Background())
	for _, o := range obs {
		if o.Labels[LabelRelease] == release && strings.HasSuffix(o.Name, fmt.Sprintf("-%d", n)) {
			return o.ID
		}
	}
	return ""
}

// While Docker is silent no copy can become ready: that time is not held against
// the release.
func TestDockerAwayIsNotTheReleasesFault(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	s.Release.ReadyPasses = 3
	h.step(s)
	h.rt.FailList(errors.New("docker is away"))
	for range 2 {
		_, _, _ = h.m.Step(t.Context(), s)
		h.clock.Advance(s.Release.ReadyTimeout.D())
	}
	h.rt.FailList(nil)
	h.until(s, KindStep)
	h.clock.Advance(s.Release.Watch.D())
	eq(t, h.until(s, KindPromoted), map[string]int{"r2": 100})
}

// A start that failed on a full disk can leave a copy Docker never starts
// again: it is made anew. One that somebody paused is left alone.
func TestACopyThatCannotStartIsMadeAnew(t *testing.T) {
	h := newHarness(t)
	s := svc(plan.StrategyBlueGreen, 2)
	h.step(s)
	obs, _ := h.rt.List(context.Background())
	broken, paused := obs[0].ID, obs[1].ID
	h.rt.AddImage(obs[0].Image)
	_ = h.rt.Stop(context.Background(), broken, 0)
	h.rt.BreakContainer(broken)
	h.rt.Pause(paused)
	again := func() { _, _, _ = h.m.Step(context.Background(), s) }
	again()
	again()
	if _, ok := h.rt.Get(broken); !ok {
		t.Fatal("removed after a start that may have failed for a moment")
	}
	again() // the third failure: it goes
	again()
	if _, ok := h.rt.Get(broken); ok || h.running("r1") != 1 {
		t.Fatalf("not made anew: %d run", h.running("r1"))
	}
	if o, ok := h.rt.Get(paused); !ok || o.Running || o.State != "paused" {
		t.Fatalf("touched the paused copy: %+v", o)
	}
}

// A copy that lost its network answers nobody, and a restart does not help.
func TestACopyOffItsNetworkIsPutBack(t *testing.T) {
	h := newHarness(t)
	s := svc(plan.StrategyBlueGreen, 2)
	h.step(s)
	obs, _ := h.rt.List(context.Background())
	for _, o := range obs {
		_ = h.rt.Disconnect(context.Background(), "zyphron", o.ID)
	}
	h.step(s)
	for _, was := range obs {
		if o, ok := h.rt.Get(was.ID); !ok || !slices.Contains(o.Networks, "zyphron") {
			t.Errorf("%s: networks %v", was.Name, o.Networks)
		}
	}
}
