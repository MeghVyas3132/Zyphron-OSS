package release

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

type clock struct{ t time.Time }

func (c *clock) Now() time.Time          { return c.t }
func (c *clock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// fakeMetrics answers per release id, matched in the upstream names.
type fakeMetrics struct {
	mu    sync.Mutex
	by    map[string]metrics.Stats
	calls int
}

func (f *fakeMetrics) set(release string, s metrics.Stats) {
	f.mu.Lock()
	f.by[release] = s
	f.mu.Unlock()
}

func (f *fakeMetrics) Stats(ups []string, _ time.Time) metrics.Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	for k, v := range f.by {
		if len(ups) > 0 && strings.Contains(ups[0], "-"+k+"-") {
			return v
		}
	}
	return metrics.Stats{}
}

type fakeJobs struct {
	mu        sync.Mutex
	code      int
	jobs      []runtime.Job
	block     bool // run until cancelled
	cancelled int
	wait      chan struct{} // nil: do not wait for it
}

// first waits for the first job: a pass starts it beside itself.
func (j *fakeJobs) first(t *testing.T) runtime.Job {
	t.Helper()
	for range 200 {
		j.mu.Lock()
		if len(j.jobs) > 0 {
			defer j.mu.Unlock()
			return j.jobs[0]
		}
		j.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no job started")
	return runtime.Job{}
}

func (j *fakeJobs) RunJob(ctx context.Context, job runtime.Job, _ io.Reader, _, _ io.Writer) (int, error) {
	j.mu.Lock()
	j.jobs = append(j.jobs, job)
	block, wait := j.block, j.wait
	j.mu.Unlock()
	if wait != nil {
		<-wait
	}
	if block {
		<-ctx.Done()
		j.mu.Lock()
		j.cancelled++
		j.mu.Unlock()
		return -1, ctx.Err()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.code, nil
}

func (j *fakeJobs) cancels() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancelled
}

func healthy(req int) metrics.Stats {
	return metrics.Stats{Requests: req, Errors5xx: 0, ErrorRate: 0, P95: 50 * time.Millisecond}
}

func failing(req int, rate float64) metrics.Stats {
	return metrics.Stats{Requests: req, Errors5xx: int(rate * float64(req)), ErrorRate: rate, P95: 50 * time.Millisecond}
}

func policy() *plan.ReleasePolicy {
	p := plan.DefaultReleasePolicy()
	p.ReadyPasses = 2
	return &p
}

type harness struct {
	t     *testing.T
	rt    *runtime.Fake
	m     *Machine
	met   *fakeMetrics
	jobs  *fakeJobs
	clock *clock
	dir   string
	all   []Event
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, rt: runtime.NewFake(), met: &fakeMetrics{by: map[string]metrics.Stats{}}, jobs: &fakeJobs{},
		clock: &clock{t: time.Unix(1_800_000_000, 0)}, dir: t.TempDir()}
	h.m = h.machine()
	return h
}

func (h *harness) machine() *Machine {
	return &Machine{RT: h.rt, Jobs: h.jobs, Metrics: h.met, Now: h.clock.Now, StateDir: h.dir, StopTimeout: time.Millisecond}
}

func (h *harness) step(s plan.Service) map[string]int {
	h.t.Helper()
	w, ev, err := h.m.Step(context.Background(), s)
	if err != nil {
		h.t.Fatalf("Step: %v", err)
	}
	h.all = append(h.all, ev...)
	out := map[string]int{}
	for k, v := range w {
		if v > 0 {
			out[k] = v
		}
	}
	return out
}

// until steps (without moving the clock) until an event of kind appears.
func (h *harness) until(s plan.Service, kind string) map[string]int {
	h.t.Helper()
	for i := 0; i < 200; i++ {
		w := h.step(s)
		if h.has(kind) {
			return w
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.t.Fatalf("no %s event; events: %v", kind, h.kinds())
	return nil
}

func (h *harness) has(kind string) bool {
	for _, e := range h.all {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func (h *harness) count(kind string) int {
	n := 0
	for _, e := range h.all {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func (h *harness) event(kind string) Event {
	for _, e := range h.all {
		if e.Kind == kind {
			return e
		}
	}
	h.t.Fatalf("no %s event", kind)
	return Event{}
}

func (h *harness) kinds() []string {
	var k []string
	for _, e := range h.all {
		k = append(k, e.Kind)
	}
	return k
}

func (h *harness) running(release string) int {
	obs, _ := h.rt.List(context.Background())
	n := 0
	for _, o := range obs {
		if o.Running && o.Labels[LabelRelease] == release {
			n++
		}
	}
	return n
}

func (h *harness) exists(release string) int {
	obs, _ := h.rt.List(context.Background())
	n := 0
	for _, o := range obs {
		if o.Labels[LabelRelease] == release {
			n++
		}
	}
	return n
}

func eq(t *testing.T, got map[string]int, want map[string]int) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("weights = %v, want %v", got, want)
	}
}

func ver(id, image string) *plan.Version {
	return &plan.Version{ReleaseID: id, Container: plan.Container{Image: image, Networks: []string{"zyphron"}}}
}

func svc(strategy string, replicas int) plan.Service {
	return plan.Service{Project: "demo", Name: "web", Port: 8080, Replicas: replicas, Strategy: strategy,
		Stable: ver("r1", "web:1"), Release: policy()}
}

// deployed returns a harness with r1 running as stable.
func deployed(t *testing.T, strategy string, replicas int) (*harness, plan.Service) {
	h := newHarness(t)
	s := svc(strategy, replicas)
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r1") != s.ReplicaCount() {
		t.Fatalf("stable not running: %d", h.running("r1"))
	}
	h.met.set("r1", healthy(1000))
	s.Candidate = ver("r2", "web:2")
	return h, s
}

func TestFirstDeployHasNoAnalysis(t *testing.T) {
	h := newHarness(t)
	s := plan.Service{Project: "demo", Name: "web", Port: 8080, Candidate: ver("r1", "web:1"), Release: policy()}
	w := h.until(s, KindPromoted)
	eq(t, w, map[string]int{"r1": 100})
	if !h.has(KindStarted) || h.met.calls != 0 {
		t.Fatalf("events %v, metrics calls %d", h.kinds(), h.met.calls)
	}
	if h.running("r1") != 1 {
		t.Fatal("first version not running")
	}
}

func TestBlueGreenHappyPath(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.met.set("r2", healthy(500))
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	if h.running("r1") != 1 {
		t.Fatal("old version not kept warm")
	}
	h.clock.Advance(s.Release.Watch.D() + time.Second)
	eq(t, h.until(s, KindPromoted), map[string]int{"r2": 100})

	// The server now compiles r2 as stable. r1 stays warm for the hold, then stops (kept).
	s.Stable, s.Candidate = s.Candidate, nil
	eq(t, h.step(s), map[string]int{"r2": 100})
	if h.running("r1") != 1 {
		t.Fatal("old version stopped before the blue-green hold")
	}
	h.clock.Advance(s.Release.BlueGreenHold.D())
	h.step(s)
	if h.running("r1") != 0 || h.exists("r1") != 1 {
		t.Fatalf("after the hold r1 should be stopped but kept: running %d exists %d", h.running("r1"), h.exists("r1"))
	}
}

func TestCanaryWalksStepsAndHolds(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	eq(t, h.until(s, KindStep), map[string]int{"r1": 95, "r2": 5})
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5}) // hold not over
	h.clock.Advance(s.Release.StepHold.D() - time.Second)
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5})
	h.clock.Advance(time.Second)
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})

	// Enough samples to judge but fewer than MinRequests: the step holds.
	h.met.set("r2", healthy(60))
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
	h.met.set("r2", healthy(500))
	eq(t, h.step(s), map[string]int{"r1": 50, "r2": 50})
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r2": 100})
	if h.count(KindPromoted) != 0 {
		t.Fatal("promoted before the post-release watch")
	}
	h.clock.Advance(s.Release.Watch.D())
	eq(t, h.step(s), map[string]int{"r2": 100})
	if h.count(KindPromoted) != 1 || h.count(KindStep) != 4 {
		t.Fatalf("events: %v", h.kinds())
	}
}

// Enough requests to judge (MinSamples) but fewer than MinRequests: the step
// advances once LowTrafficWait has passed, and says it did on low traffic.
func TestCanaryStepOnFewRequestsSaysSo(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(70))
	h.until(s, KindStep)
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5})
	h.clock.Advance(s.Release.LowTrafficWait.D())
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
	if e := h.event(KindLowTraffic); !strings.Contains(e.Message, "70") {
		t.Fatalf("low traffic event: %+v (events %v)", e, h.kinds())
	}
}

// A blue-green watch that saw no requests promotes, but says it judged on
// health checks alone.
func TestBlueGreenWatchWithoutRequestsSaysSo(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.met.set("r2", healthy(0))
	h.until(s, KindStep)
	h.clock.Advance(s.Release.Watch.D() + time.Second)
	h.until(s, KindPromoted)
	if e := h.event(KindLowTraffic); !strings.Contains(e.Message, "0 requests") {
		t.Fatalf("low traffic event: %+v (events %v)", e, h.kinds())
	}
}

func TestCanaryLowTrafficPromotesOnHealth(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(3))
	h.until(s, KindStep)
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5})
	h.clock.Advance(s.Release.LowTrafficWait.D())
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
	if e := h.event(KindLowTraffic); !strings.Contains(e.Message, "health checks") {
		t.Fatalf("low traffic event: %+v", e)
	}
}

func TestCanaryBreachRollsBack(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	h.met.set("r2", failing(500, 0.1))
	eq(t, h.step(s), map[string]int{"r1": 100})
	e := h.event(KindRolledBack)
	if !strings.Contains(e.Message, "10.0%") || e.Numbers["candidate_error_rate"] != 0.1 || e.Release != "r2" || e.Service != "demo-web" {
		t.Fatalf("rollback event: %+v", e)
	}
	// Traffic moves first: the candidate keeps running until Caddy has the
	// new weights and in-flight requests have drained, or they would get 502s.
	if h.running("r2") != 1 {
		t.Fatal("candidate stopped in the same pass that moved traffic off it")
	}
	h.clock.Advance(2 * time.Second)
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r2") != 1 {
		t.Fatal("candidate stopped before the drain ended")
	}
	h.clock.Advance(5 * time.Second)
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r2") != 0 || h.exists("r2") != 1 {
		t.Fatal("candidate should be stopped and kept after the drain")
	}
	h.clock.Advance(time.Hour)
	eq(t, h.step(s), map[string]int{"r1": 100}) // stays rolled back
	if h.count(KindRolledBack) != 1 {
		t.Fatalf("rollback reported twice: %v", h.kinds())
	}
}

func TestPostReleaseWatchRollsBack(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.met.set("r2", healthy(500))
	eq(t, h.until(s, KindStep), map[string]int{"r2": 100})
	h.clock.Advance(time.Minute)
	h.met.set("r2", failing(500, 0.2))
	eq(t, h.step(s), map[string]int{"r1": 100})
	if !h.has(KindRolledBack) || h.has(KindPromoted) {
		t.Fatalf("events: %v", h.kinds())
	}
	if h.running("r1") != 1 {
		t.Fatal("stable not serving after rollback")
	}
}

func TestReleaseCommandFailureKeepsStable(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	s.Candidate.ReleaseCommand = []string{"migrate", "up"}
	h.jobs.code = 1
	eq(t, h.until(s, KindFailed), map[string]int{"r1": 100})
	if len(h.jobs.jobs) != 1 || h.jobs.jobs[0].Image != "web:2" || strings.Join(h.jobs.jobs[0].Cmd, " ") != "migrate up" {
		t.Fatalf("jobs: %+v", h.jobs.jobs)
	}
	if h.has(KindStep) || h.running("r2") != 0 {
		t.Fatal("traffic shifted or candidate left running after a failed release command")
	}
}

func TestReleaseCommandRunsBeforeTraffic(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	if len(h.jobs.jobs) != 1 {
		t.Fatalf("release command ran %d times", len(h.jobs.jobs))
	}
}

// A release command sees what the version sees: all its networks (an app
// moved from Compose finds its database there) and its volumes.
func TestReleaseCommandGetsNetworksAndVolumes(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	s.Candidate.Container.Networks = []string{"zyphron", "legacy_default"}
	s.Candidate.Container.Volumes = []plan.Mount{{Source: "uploads", Target: "/data"}, {Source: "/srv/cfg", Target: "/cfg", ReadOnly: true}}
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	j := h.jobs.jobs[0]
	if j.Network != "zyphron" || !slices.Equal(j.Networks, []string{"legacy_default"}) ||
		!slices.Equal(j.Binds, []string{"uploads:/data", "/srv/cfg:/cfg:ro"}) {
		t.Fatalf("job %+v", j)
	}
}

// A release command that hangs (a migration waiting on a lock) fails the
// release after its timeout, and is stopped.
func TestReleaseCommandTimesOut(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.jobs.block = true
	for i := 0; i < 5; i++ {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	h.clock.Advance(s.Release.CommandTimeout.D() + time.Second)
	eq(t, h.until(s, KindFailed), map[string]int{"r1": 100})
	if e := h.event(KindFailed); !strings.Contains(e.Message, "timed out") {
		t.Fatalf("failed event: %+v", e)
	}
	waitCancels(t, h.jobs, 1)
}

// Aborting a release, or a newer release, stops its running release command.
func TestReleaseCommandStoppedOnAbort(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.jobs.block = true
	for i := 0; i < 5; i++ {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	s.Action, s.ActionRevision = plan.ActionAbort, 7
	h.until(s, KindRolledBack)
	waitCancels(t, h.jobs, 1)
}

func TestReleaseCommandStoppedByNewerRelease(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	s.Candidate.ReleaseCommand = []string{"migrate"}
	h.jobs.block = true
	for i := 0; i < 5; i++ {
		eq(t, h.step(s), map[string]int{"r1": 100})
	}
	s.Candidate = ver("r3", "web:3")
	h.step(s)
	waitCancels(t, h.jobs, 1)
}

func waitCancels(t *testing.T, j *fakeJobs, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); j.cancels() < n; {
		if time.Now().After(deadline) {
			t.Fatalf("release command cancelled %d times, want %d", j.cancels(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCandidateNeverReadyFails(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.rt.Unhealthy("web:2")
	eq(t, h.step(s), map[string]int{"r1": 100})
	h.clock.Advance(s.Release.ReadyTimeout.D() + time.Second)
	eq(t, h.step(s), map[string]int{"r1": 100})
	if e := h.event(KindFailed); !strings.Contains(e.Message, "ready") {
		t.Fatalf("failed event: %+v", e)
	}
	if h.running("r2") != 0 {
		t.Fatal("unready candidate left running")
	}
}

func TestResumeAfterRestart(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
	h.clock.Advance(time.Minute) // half the hold

	h.m = h.machine() // agent restart
	before := len(h.all)
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
	if len(h.all) != before {
		t.Fatalf("restart emitted events: %v", h.kinds()[before:])
	}
	h.clock.Advance(time.Minute) // the rest of the hold, measured from before the restart
	eq(t, h.step(s), map[string]int{"r1": 50, "r2": 50})
}

// The agent's metrics start empty after a restart: a step is not judged on
// the few requests seen since, as if they had been gathered over the whole
// step. The low-traffic wait counts from the restart.
func TestRestartDoesNotJudgeOnAnEmptyWindow(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(70)) // enough to judge, fewer than min_requests
	h.until(s, KindStep)
	h.clock.Advance(s.Release.LowTrafficWait.D() + time.Second) // the agent was down meanwhile
	h.m = h.machine()
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5})
	h.clock.Advance(s.Release.LowTrafficWait.D())
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
}

func TestManualPromotePauseAbort(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)

	s.Action, s.ActionRevision = plan.ActionPause, 7
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5})
	h.clock.Advance(time.Hour)
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5})
	h.m = h.machine() // the same action revision is not applied twice
	h.step(s)
	if h.count(KindPaused) != 1 {
		t.Fatalf("pause events: %v", h.kinds())
	}

	s.Action, s.ActionRevision = plan.ActionResume, 8
	eq(t, h.step(s), map[string]int{"r1": 95, "r2": 5}) // the hold restarts
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})

	s.Action, s.ActionRevision = plan.ActionPromote, 9
	eq(t, h.step(s), map[string]int{"r2": 100})
	if e := h.event(KindPromoted); !strings.Contains(e.Message, "manual") {
		t.Fatalf("promote event: %+v", e)
	}

	t.Run("abort", func(t *testing.T) {
		h, s := deployed(t, plan.StrategyCanary, 1)
		h.met.set("r2", healthy(500))
		h.until(s, KindStep)
		s.Action, s.ActionRevision = plan.ActionAbort, 3
		eq(t, h.step(s), map[string]int{"r1": 100})
		if e := h.event(KindRolledBack); !strings.Contains(e.Message, "abort") {
			t.Fatalf("abort event: %+v", e)
		}
		h.clock.Advance(6 * time.Second) // past the drain
		eq(t, h.step(s), map[string]int{"r1": 100})
		if h.running("r2") != 0 {
			t.Fatal("candidate running after abort")
		}
	})
}

func TestRollingReplacesOneAtATime(t *testing.T) {
	h, s := deployed(t, plan.StrategyRolling, 3)
	h.met.set("r2", healthy(500))
	minRunning, maxRunning := 99, 0
	for i := 0; i < 300 && !h.has(KindPromoted); i++ {
		h.step(s)
		n := h.running("r1") + h.running("r2")
		minRunning, maxRunning = min(minRunning, n), max(maxRunning, n)
		h.clock.Advance(time.Second)
		if h.running("r2") == 3 {
			h.clock.Advance(s.Release.Watch.D())
		}
	}
	if !h.has(KindPromoted) {
		t.Fatalf("rolling never finished: %v", h.kinds())
	}
	if minRunning < 3 || maxRunning > 4 {
		t.Fatalf("running containers went from %d to %d; want 3..4 (one at a time)", minRunning, maxRunning)
	}
	if h.running("r1") != 0 || h.running("r2") != 3 {
		t.Fatalf("end state: r1 %d r2 %d", h.running("r1"), h.running("r2"))
	}
	eq(t, h.step(s), map[string]int{"r2": 100})
}

func TestRecreateRefusedForRoutedService(t *testing.T) {
	s := svc(plan.StrategyRecreate, 1)
	p := plan.Plan{Services: []plan.Service{s}, Routes: []plan.Route{{Hosts: []string{"demo.zyphron.example"},
		Upstreams: []plan.Upstream{{Service: s.ID(), Port: 8080, Weight: 1}}}}}
	if err := p.Validate(); err == nil {
		t.Fatal("plan validation accepted recreate for a routed service")
	}
	// Unrouted (a worker): the old version stops before the new one starts.
	h, s := deployed(t, plan.StrategyRecreate, 1)
	h.until(s, KindPromoted)
	calls := strings.Join(h.rt.Calls, "\n")
	stop, start := strings.Index(calls, "stop "), strings.LastIndex(calls, "create demo-web-r2-1")
	if stop < 0 || start < 0 || stop > start {
		t.Fatalf("recreate must stop r1 before creating r2:\n%s", calls)
	}
}

func TestStableDiesDuringCanary(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 1)
	h.met.set("r2", healthy(500))
	h.until(s, KindStep)
	h.clock.Advance(s.Release.StepHold.D())
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})

	// Stable dies and cannot come back healthy; meanwhile the candidate breaches.
	obs, _ := h.rt.List(context.Background())
	for _, o := range obs {
		if o.Labels[LabelRelease] == "r1" {
			h.rt.Kill(o.ID)
		}
	}
	h.rt.Unhealthy("web:1")
	h.met.set("r2", failing(500, 0.1))
	h.clock.Advance(s.Release.StepHold.D())
	// Weights are not silently moved to 100 % candidate, nor to a dead stable.
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
	eq(t, h.step(s), map[string]int{"r1": 75, "r2": 25})
	if h.count(KindStableUnhealthy) != 1 || h.has(KindRolledBack) || h.count(KindStep) != 2 {
		t.Fatalf("events: %v", h.kinds())
	}
	// Stable recovers: the pending rollback happens.
	h.rt.Recover("web:1")
	eq(t, h.step(s), map[string]int{"r1": 100})
	if !h.has(KindRolledBack) {
		t.Fatalf("no rollback once stable recovered: %v", h.kinds())
	}
}

func TestOldVersionsArePruned(t *testing.T) {
	h, s := deployed(t, plan.StrategyBlueGreen, 1)
	h.met.set("r2", healthy(500))
	h.met.set("r3", healthy(500))
	for _, next := range []string{"r2", "r3"} {
		s.Candidate = ver(next, "web:"+next)
		h.until(s, KindStep)
		h.clock.Advance(s.Release.Watch.D())
		h.until(s, KindPromoted)
		h.all = nil
		s.Stable, s.Candidate = s.Candidate, nil
		h.step(s)
	}
	// Stable r3 and the previous release r2 remain; r1 is gone.
	if h.exists("r1") != 0 || h.exists("r2") != 1 || h.running("r3") != 1 {
		t.Fatalf("r1 %d, r2 %d, r3 running %d", h.exists("r1"), h.exists("r2"), h.running("r3"))
	}
}

// Lowering replicas stops the extra ones once the proxy has stopped sending
// them requests (after the drain), not at the next release.
func TestFewerReplicasStopsTheExtraOnes(t *testing.T) {
	h, s := deployed(t, plan.StrategyCanary, 3)
	s.Candidate = nil
	eq(t, h.step(s), map[string]int{"r1": 100})
	if h.running("r1") != 3 {
		t.Fatalf("running %d", h.running("r1"))
	}
	s.Replicas = 1
	h.step(s)
	if h.running("r1") != 3 {
		t.Fatal("extra replicas stopped before the drain")
	}
	h.clock.Advance(6 * time.Second)
	for i := 0; i < 5 && h.exists("r1") > 1; i++ {
		h.step(s)
	}
	if h.running("r1") != 1 || h.exists("r1") != 1 {
		t.Fatalf("running %d, existing %d", h.running("r1"), h.exists("r1"))
	}
}

// A pass's events reach the outbox before its state is saved: a crash in
// between cannot lose them. When the outbox fails, the state is not saved,
// so the next pass emits the same events (same ids) again.
func TestEventsQueuedBeforeStateIsSaved(t *testing.T) {
	h := newHarness(t)
	s := svc(plan.StrategyCanary, 1)
	s.Candidate = ver("r2", "web:2")
	state := filepath.Join(h.dir, "demo-web.json")
	var failed, queued []Event
	fail := true
	h.m.Outbox = func(evs []Event) error {
		if _, err := os.Stat(state); err == nil && fail {
			t.Error("the state was saved before its events were queued")
		}
		if fail {
			failed = append(failed, evs...)
			return errors.New("disk full")
		}
		queued = append(queued, evs...)
		return nil
	}
	if _, _, err := h.m.Step(context.Background(), s); err == nil || len(failed) == 0 {
		t.Fatalf("outbox failure: err %v, events %v", err, failed)
	}
	if _, err := os.Stat(state); err == nil {
		t.Fatal("state saved although its events were not queued")
	}
	fail = false
	if _, _, err := h.m.Step(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if len(queued) == 0 || queued[0].ID != failed[0].ID {
		t.Fatalf("retried events %v, first try %v", queued, failed)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatal("state not saved once its events were queued")
	}
}
