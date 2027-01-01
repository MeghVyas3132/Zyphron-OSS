package release

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Event kinds.
const (
	KindStarted         = "release.started"
	KindStep            = "release.step"
	KindPromoted        = "release.promoted"
	KindRolledBack      = "release.rolled_back"
	KindFailed          = "release.failed"
	KindPaused          = "release.paused"
	KindResumed         = "release.resumed"
	KindLowTraffic      = "release.low_traffic"
	KindStableUnhealthy = "incident.stable_unhealthy"
	KindStableRecovered = "incident.stable_recovered"
)

// Event is one decision of a release, with the numbers behind it. ID is unique
// and stable (release id + sequence), so delivery can be retried.
type Event struct {
	ID      string `json:"id"`
	Service string `json:"service"`
	Release string `json:"release"`
	Kind    string `json:"kind"`
	// Subject says which one, when a service can have several of a kind (a
	// cron job, a disk): each opens and resolves on its own.
	Subject string             `json:"subject,omitempty"`
	Message string             `json:"message"`
	Numbers map[string]float64 `json:"numbers,omitempty"`
	At      time.Time          `json:"at"`
	// Notified: the agent emailed it already (the self-deploy keeper's
	// failure, sent directly); the server does not email it again.
	Notified bool `json:"notified,omitempty"`
}

// StatsSource gives per-upstream request stats (metrics.Window satisfies it).
type StatsSource interface {
	Stats(upstreams []string, since time.Time) metrics.Stats
}

// JobRunner runs the release command (runtime.Docker satisfies it).
type JobRunner interface {
	RunJob(ctx context.Context, j runtime.Job, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

// Prober sends an HTTP GET to path on upstream (host:port on the service
// network) and returns the status code (proxy.Prober satisfies it).
type Prober interface {
	Probe(ctx context.Context, upstream, path string) (int, error)
}

// BodyProber also returns the start of the answer's body: the keeper quotes
// it, so a failed self-deploy says what the new server reported.
type BodyProber interface {
	ProbeBody(ctx context.Context, upstream, path string) (int, string, error)
}

// Machine runs the releases of plan services. Step is called on every tick for
// each service and never waits: each call moves a release forward at most as far
// as the clock, health and metrics allow. State survives agent restarts.
type Machine struct {
	RT          runtime.Runtime
	Jobs        JobRunner // optional; required for services with a release command
	Metrics     StatsSource
	Probe       Prober // HTTP readiness; nil checks container health only
	Now         func() time.Time
	StateDir    string
	StopTimeout time.Duration // grace period for stopping a version (default 30s)
	// Drain is how long a version keeps running after traffic moved off it,
	// so the proxy has the new weights and in-flight requests finish (default 5s).
	Drain time.Duration
	// Keeper guards releases of Zyphron's own server (nil: no extra checks).
	Keeper *Keeper
	// Outbox, when set, durably queues a pass's events before its state is
	// saved (the agent's event queue); Step then still returns them. When it
	// fails (a full disk) the release goes on, a rollback above all: the events
	// wait in memory, and the state is saved once they are queued.
	Outbox func([]Event) error
	// InlineWait is how long one Step waits for image pulls and container stops
	// (default 2s); slower ones finish in the background and later ticks go on.
	InlineWait time.Duration

	mu     sync.Mutex
	states map[string]*State
	unsent map[string][]Event     // service -> events the Outbox did not take yet
	jobs   map[string]*releaseJob // service/release -> running release command
	// started is this machine's first pass, or the first one after Docker
	// was away: metrics before it were never seen.
	started time.Time
	blind   time.Time             // since when Docker does not answer; zero while it does
	bg      map[string]chan error // pulls and stops still running
	memory  map[string]int        // container id -> the limit in MB it is known to have, at least
	starts  runtime.StartFailures
}

// away is how long Docker has to be silent for a release's time to start over.
const away = time.Minute

type jobResult struct {
	code int
	err  error
}

// releaseJob is a release command running in the background.
type releaseJob struct {
	done   chan jobResult
	cancel context.CancelFunc
}

// stopJobs stops service's release commands other than keep's.
func (m *Machine) stopJobs(service, keep string) {
	for key, j := range m.jobs {
		if svc, rel, _ := strings.Cut(key, "/"); svc == service && rel != keep {
			j.cancel()
			delete(m.jobs, key)
		}
	}
}

// dataSince is the start of the traffic window for a period that began at
// from: not before this machine began collecting metrics. Deadlines count from
// it too: nothing was started or looked at while the agent was away.
func (m *Machine) dataSince(from time.Time) time.Time {
	if from.Before(m.started) {
		return m.started
	}
	return from
}

func (p *pass) commandTimeout() time.Duration {
	if t := p.pol.CommandTimeout.D(); t > 0 {
		return t
	}
	return 10 * time.Minute
}

// pass is the context of one Step call.
type pass struct {
	m      *Machine
	ctx    context.Context
	s      plan.Service
	st     *State
	pol    plan.ReleasePolicy
	now    time.Time
	events []Event
	have   map[string]runtime.Observed // version container name -> observed
	strays int                         // release commands of an agent before this one, still stopping
	until  time.Time                   // wall-clock end of this Step's inline wait
}

// Step advances the release of s and returns the route weights (release id ->
// weight) and the events it produced.
func (m *Machine) Step(ctx context.Context, s plan.Service) (map[string]int, []Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states == nil {
		m.states, m.jobs, m.bg = map[string]*State{}, map[string]*releaseJob{}, map[string]chan error{}
		m.unsent, m.memory = map[string][]Event{}, map[string]int{}
	}
	st, ok := m.states[s.ID()]
	if !ok {
		var err error
		if st, err = loadState(m.StateDir, s.ID()); err != nil {
			return nil, nil, err
		}
		m.states[s.ID()] = st
	}
	before := cloneState(st)
	wait := m.InlineWait
	if wait <= 0 {
		wait = 2 * time.Second
	}
	p := &pass{m: m, ctx: ctx, s: s, st: st, now: m.Now(), pol: plan.DefaultReleasePolicy(), until: time.Now().Add(wait)}
	if s.Release != nil {
		p.pol = *s.Release
	}
	if s.Candidate != nil && st.Release == s.Candidate.ReleaseID {
		if st.Policy != nil {
			p.pol, p.s.Strategy = *st.Policy, st.Strategy
		}
		if st.StableSpec != nil {
			p.s.Stable = st.StableSpec
		}
	} else if s.Candidate != nil && st.Phase == PhasePromoted && st.Spec != nil &&
		(s.Stable == nil || s.Stable.ReleaseID != st.Release) {
		// The agent promoted st.Release but the plan has not caught up (the server
		// replaced the release before hearing): the new release goes over what serves.
		p.s.Stable = st.Spec
	}
	obs, err := p.observe()
	if err != nil {
		if m.blind.IsZero() {
			m.blind = p.now
		}
		return nil, nil, err
	}
	if m.started.IsZero() || !m.blind.IsZero() && p.now.Sub(m.blind) > away {
		m.started = p.now
	}
	m.blind = time.Time{}
	err = errors.Join(p.stopStrays(obs), p.raiseMemory(s.Stable, s.Candidate)) // the plan's, not those pinned for a release
	if s.Candidate == nil {
		err = errors.Join(err, p.steady())
	} else {
		err = errors.Join(err, p.release())
	}
	waiting := m.unsent[s.ID()]
	if evs := append(slices.Clone(waiting), p.events...); m.Outbox != nil && len(evs) > 0 {
		// Queued before the state that produced them is saved: a crash in
		// between repeats the transition (same event ids) rather than losing them.
		if oerr := m.Outbox(evs); oerr != nil {
			m.unsent[s.ID()] = evs
			return maps.Clone(st.Weights), p.events, errors.Join(err, fmt.Errorf("queue events: %w", oerr))
		}
		delete(m.unsent, s.ID())
	}
	if len(waiting) > 0 || !reflect.DeepEqual(before, *st) {
		if serr := saveState(m.StateDir, st); serr != nil {
			err = errors.Join(err, serr)
		}
	}
	return maps.Clone(st.Weights), p.events, err
}

func cloneState(st *State) State {
	c := *st
	c.Weights = maps.Clone(st.Weights)
	return c
}

func (p *pass) observe() ([]runtime.Observed, error) {
	obs, err := p.m.RT.List(p.ctx)
	if err != nil {
		return nil, err
	}
	p.have = map[string]runtime.Observed{}
	for _, o := range obs {
		if o.Labels[runtime.LabelService] == p.s.ID() && o.Labels[LabelRelease] != "" {
			p.have[o.Name] = o
		}
	}
	return obs, nil
}

// stopStrays stops and removes the service's release commands that nobody
// waits for: they outlived the agent that ran them, and another one must not
// start beside them.
func (p *pass) stopStrays(obs []runtime.Observed) error {
	var errs []error
	for _, o := range obs {
		key := o.Labels[LabelCommand]
		if svc, _, _ := strings.Cut(key, "/"); svc != p.s.ID() || p.m.jobs[key] != nil {
			continue
		}
		done, err := true, error(nil)
		if o.Running {
			done, err = p.stopContainer(o.ID)
		}
		if done && err == nil {
			err = p.m.RT.Remove(p.ctx, o.ID)
		}
		if !done || err != nil {
			p.strays++
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// raiseMemory gives the copies there are the memory the plan has come to allow
// them (the OOM rule raised it), without restarting them. A lower limit waits
// for the next release: the kernel would kill a copy that uses more.
func (p *pass) raiseMemory(versions ...*plan.Version) error {
	ad, ok := p.m.RT.(runtime.Adopter)
	if !ok {
		return nil
	}
	var errs []error
	for _, v := range versions {
		for _, o := range p.have {
			if v == nil || o.Labels[LabelRelease] != v.ReleaseID || v.Container.MemoryMB <= p.m.memory[o.ID] {
				continue
			}
			mb := v.Container.MemoryMB
			in, err := ad.Inspect(p.ctx, o.ID)
			if err == nil && in.MemoryMB != 0 && in.MemoryMB < mb { // 0: it has no limit
				err = ad.Update(p.ctx, o.ID, mb, 0, "")
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			p.m.memory[o.ID] = mb
		}
	}
	return errors.Join(errs...)
}

func (p *pass) emit(kind, msg string, numbers map[string]float64) {
	p.st.Seq++
	rel := p.st.Release
	if rel == "" {
		rel = p.st.Stable
	}
	p.events = append(p.events, Event{ID: fmt.Sprintf("%s-%s-%d", p.s.ID(), rel, p.st.Seq), Service: p.s.ID(),
		Release: rel, Kind: kind, Message: msg, Numbers: numbers, At: p.now})
}

func (p *pass) drain() time.Duration {
	if p.m.Drain > 0 {
		return p.m.Drain
	}
	return 5 * time.Second
}

func (p *pass) stopTimeout() time.Duration {
	if p.m.StopTimeout > 0 {
		return p.m.StopTimeout
	}
	return 30 * time.Second
}

// ---- containers ----

// bg runs fn once per key in the background and waits for it until the Step's
// inline wait ends. done reports that it finished (err is its result, reported
// once); otherwise a later Step picks it up.
func (p *pass) bg(key string, timeout time.Duration, fn func(ctx context.Context) error) (done bool, err error) {
	ch, ok := p.m.bg[key]
	if !ok {
		ch = make(chan error, 1)
		p.m.bg[key] = ch
		ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), timeout)
		go func() {
			defer cancel()
			ch <- fn(ctx)
		}()
	}
	t := time.NewTimer(max(time.Until(p.until), 0))
	defer t.Stop()
	select {
	case err := <-ch:
		delete(p.m.bg, key)
		return true, err
	case <-t.C:
		return false, nil
	}
}

// ensure makes the first n replicas of v exist and run.
func (p *pass) ensure(v plan.Version, n int) error { return p.ensureRange(v, 1, n) }

// ensureRange makes replicas from..to (1-based, inclusive) of v exist and run.
func (p *pass) ensureRange(v plan.Version, from, to int) error {
	var errs []error
	for i, c := range VersionContainers(p.s, v) {
		if i+1 < from || i+1 > to {
			continue
		}
		if o, ok := p.have[c.Name]; ok {
			if o.State == "paused" {
				continue // somebody's doing, or a drill's: only they wake it
			}
			if !o.Running {
				delete(p.m.bg, "stop "+o.ID) // of the last time it ran
				if _, err := p.m.starts.Start(p.ctx, p.m.RT, o); err != nil {
					errs = append(errs, err)
					continue
				}
				o.Running = true
				p.have[c.Name] = o
			}
			if err := runtime.Rejoin(p.ctx, p.m.RT, o, c); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if have, err := p.m.RT.HasImage(p.ctx, c.Image); err != nil || !have {
			image := c.Image
			done, err := p.bg("pull "+image, 30*time.Minute, func(ctx context.Context) error { return p.m.RT.Pull(ctx, image) })
			if !done {
				continue // still pulling
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		for _, n := range c.Networks {
			if err := p.m.RT.EnsureNetwork(p.ctx, n); err != nil {
				errs = append(errs, err)
			}
		}
		id, err := p.m.RT.Create(p.ctx, c, VersionLabels(p.s, v))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := p.m.RT.Start(p.ctx, id); err != nil {
			errs = append(errs, err)
		}
		p.have[c.Name] = runtime.Observed{ID: id, Name: c.Name, Image: c.Image, Labels: VersionLabels(p.s, v), Running: err == nil}
	}
	return errors.Join(errs...)
}

// healthy reports whether the first n replicas of release all run and pass their checks.
func (p *pass) healthy(release string, n int) bool {
	for i := 1; i <= n; i++ {
		o, ok := p.have[fmt.Sprintf("%s-%s-%d", p.s.ID(), release, i)]
		if !ok || !o.Running {
			return false
		}
		if ok, err := p.m.RT.Healthy(p.ctx, o.ID); err != nil || !ok {
			return false
		}
		if !p.answers(release, i) {
			return false
		}
	}
	return true
}

// answers reports whether replica i of release answers HTTP with a non-5xx
// status on the health path (workers without a port are not probed).
func (p *pass) answers(release string, i int) bool {
	if p.m.Probe == nil || p.s.Port == 0 {
		return true
	}
	path := p.s.HealthPath
	if path == "" {
		path = "/"
	}
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	code, err := p.m.Probe.Probe(ctx, fmt.Sprintf("%s-%s-%d:%d", p.s.ID(), release, i, p.s.Port), path)
	return err == nil && code > 0 && code < 500
}

// testFailures is how many passes in a row test requests must fail.
const testFailures = 3

// testRequests stands in for visitors a quiet site does not have: it asks the
// candidate for the front page and the health path, and returns why the release
// is bad once it failed several times in a row where the old version answers.
func (p *pass) testRequests(cand metrics.Stats) string {
	if p.m.Probe == nil || p.s.Port == 0 || p.st.Stable == "" || cand.Requests >= p.pol.MinSamples {
		p.st.TestFails = 0
		return ""
	}
	asked := false // whether the last version asked had a copy to ask
	ask := func(release, path string) (bool, string) {
		asked = false
		ctx, cancel := context.WithTimeout(p.ctx, 3*time.Second)
		defer cancel()
		// Any copy: with a rolling release each version may lack some.
		for i := 1; i <= p.s.ReplicaCount(); i++ {
			if o, ok := p.have[fmt.Sprintf("%s-%s-%d", p.s.ID(), release, i)]; !ok || !o.Running {
				continue
			}
			asked = true
			code, err := p.m.Probe.Probe(ctx, fmt.Sprintf("%s-%s-%d:%d", p.s.ID(), release, i, p.s.Port), path)
			if err != nil {
				return false, "no answer"
			}
			return code > 0 && code < 500, fmt.Sprintf("status %d", code)
		}
		return true, "" // nothing to ask
	}
	paths := []string{"/"}
	if h := p.s.HealthPath; h != "" && h != "/" {
		paths = append(paths, h)
	}
	for _, path := range paths {
		ok, got := ask(p.st.Release, path)
		if ok {
			continue
		}
		if old, _ := ask(p.st.Stable, path); !old {
			continue // the old version fails too: the release did not break it
		}
		if p.st.TestFails++; p.st.TestFails < testFailures {
			return ""
		}
		old := "the old version answers them"
		if !asked {
			old = "the old version is stopped, so it could not be asked"
		}
		return fmt.Sprintf("%d test requests in a row to %s failed (%s), and %s", testFailures, path, got, old)
	}
	p.st.TestFails = 0
	return ""
}

// candidateDown looks whether any copy of the candidate that should have visitors
// runs and is healthy. With none, no request reaches it, so none is counted as
// failed. why is set once that was so for several passes in a row.
func (p *pass) candidateDown() (down bool, why string) {
	n := p.s.ReplicaCount()
	if p.s.EffectiveStrategy() == plan.StrategyRolling && p.st.Phase == PhaseReleasing {
		n = p.st.Rolled
	}
	if p.anyHealthy(p.st.Release, 1, n) {
		p.st.DownPasses = 0
		return false, ""
	}
	if p.st.DownPasses++; p.st.DownPasses < testFailures {
		return true, ""
	}
	return true, fmt.Sprintf("the new version stopped working: %d checks in a row found no copy of it running and healthy", testFailures)
}

// anyHealthy reports whether at least one of replicas from..to of release serves.
func (p *pass) anyHealthy(release string, from, to int) bool {
	for i := from; i <= to; i++ {
		o, ok := p.have[fmt.Sprintf("%s-%s-%d", p.s.ID(), release, i)]
		if ok && o.Running {
			if ok, err := p.m.RT.Healthy(p.ctx, o.ID); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// stop stops the running replicas of release (they are kept for rollback);
// only replica n when n > 0.
func (p *pass) stop(release string, n int) error {
	var errs []error
	for name, o := range p.have {
		if o.Labels[LabelRelease] != release || !o.Running {
			continue
		}
		if n > 0 && name != fmt.Sprintf("%s-%s-%d", p.s.ID(), release, n) {
			continue
		}
		done, err := p.stopContainer(o.ID)
		if !done {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		o.Running = false
		p.have[name] = o
	}
	return errors.Join(errs...)
}

// recreates reports whether the service must never run twice (a worker, two of
// which would do the same work).
func (p *pass) recreates() bool { return p.s.EffectiveStrategy() == plan.StrategyRecreate }

// alone stops every version but release and reports whether they all have
// stopped, which can take longer than this pass.
func (p *pass) alone(release string) (bool, error) {
	var errs []error
	alone := true
	for name, o := range p.have {
		if o.Labels[LabelRelease] == release || !o.Running {
			continue
		}
		done, err := p.stopContainer(o.ID)
		if !done || err != nil {
			alone = false
			errs = append(errs, err)
			continue
		}
		o.Running = false
		p.have[name] = o
	}
	return alone, errors.Join(errs...)
}

// stopContainer stops a container, in the background if it takes long.
func (p *pass) stopContainer(id string) (done bool, err error) {
	timeout := p.stopTimeout()
	return p.bg("stop "+id, timeout+30*time.Second, func(ctx context.Context) error { return p.m.RT.Stop(ctx, id, timeout) })
}

// prune removes the containers of releases not in keep.
func (p *pass) prune(keep ...string) error {
	var errs []error
	for name, o := range p.have {
		rel := o.Labels[LabelRelease]
		if rel == "" || containsStr(keep, rel) {
			continue
		}
		if o.Running {
			done, err := p.stopContainer(o.ID)
			if !done {
				continue
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := p.m.RT.Remove(p.ctx, o.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(p.have, name)
	}
	return errors.Join(errs...)
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x != "" && x == s {
			return true
		}
	}
	return false
}

// ---- steady state (no release in progress) ----

func (p *pass) steady() error {
	st := p.st
	if st.Release != "" {
		if !terminal(st.Phase) && st.Weights[st.Release] == 0 {
			// The server dropped a release in progress. One with traffic keeps it
			// until stable is ready (below).
			_ = p.stop(st.Release, 0)
		}
		if terminal(st.Phase) && st.Phase != PhasePromoted {
			st.Failed = st.Release
		}
		if st.StableDown { // promoted by the owner, or dropped, while it was held
			p.emit(KindStableRecovered, "the release that waited for stable is over", nil)
		}
		st.Release, st.Phase, st.PausedOf, st.Pending, st.StableDown = "", "", "", "", false
	}
	if p.s.Stable == nil {
		st.Weights = map[string]int{}
		return nil
	}
	stable := p.s.Stable.ReleaseID
	if st.Stable != stable {
		if st.Stable != "" {
			st.Previous = st.Stable
		}
		st.Stable = stable
	}
	if st.Failed == stable {
		st.Failed = ""
	}
	if p.recreates() {
		if ok, err := p.alone(stable); !ok {
			return err
		}
	}
	var errs []error
	n := p.s.ReplicaCount()
	if err := p.ensure(*p.s.Stable, n); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, p.leave())
	target := map[string]int{stable: 100}
	if len(st.Weights) > 0 && !maps.Equal(st.Weights, target) {
		// Traffic is on another version (the agent promoted a release the plan
		// dropped): it serves until stable is ready.
		if !p.healthy(stable, n) {
			keep := append([]string{stable, st.Previous, st.Failed}, st.Leaving...)
			for rel := range st.Weights {
				keep = append(keep, rel)
			}
			errs = append(errs, p.prune(keep...))
			return errors.Join(errs...)
		}
		for rel := range st.Weights {
			switch rel {
			case stable:
			case st.Failed:
				st.SwitchedBack = p.now
			default:
				st.Previous, st.WarmUntil = rel, p.now.Add(p.drain())
			}
		}
	}
	if st.Previous != "" && !p.now.Before(st.WarmUntil) {
		if err := p.stop(st.Previous, 0); err != nil {
			errs = append(errs, err)
		}
	}
	if st.Failed != "" && !p.now.Before(st.SwitchedBack.Add(p.drain())) {
		if err := p.stop(st.Failed, 0); err != nil {
			errs = append(errs, err)
		}
	}
	if err := p.prune(append([]string{stable, st.Previous, st.Failed}, st.Leaving...)...); err != nil {
		errs = append(errs, err)
	}
	if err := p.trim(stable, n); err != nil {
		errs = append(errs, err)
	}
	st.Weights = target
	return errors.Join(errs...)
}

// trim removes release's replicas above n (replicas were lowered) once the
// drain has passed since they were first seen: the proxy stopped routing to
// them with the same plan.
func (p *pass) trim(release string, n int) error {
	prefix := fmt.Sprintf("%s-%s-", p.s.ID(), release)
	var extra []string
	for name := range p.have {
		if i, err := strconv.Atoi(strings.TrimPrefix(name, prefix)); err == nil && strings.HasPrefix(name, prefix) && i > n {
			extra = append(extra, name)
		}
	}
	st := p.st
	switch {
	case len(extra) == 0:
		st.TrimAt = time.Time{}
		return nil
	case st.TrimAt.IsZero():
		st.TrimAt = p.now.Add(p.drain())
		return nil
	case p.now.Before(st.TrimAt):
		return nil
	}
	var errs []error
	for _, name := range extra {
		o := p.have[name]
		if o.Running {
			done, err := p.stopContainer(o.ID)
			if !done {
				continue
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := p.m.RT.Remove(p.ctx, o.ID); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(p.have, name)
	}
	return errors.Join(errs...)
}

// ---- a release in progress ----

func (p *pass) release() error {
	st, cand := p.st, p.s.Candidate.ReleaseID
	if st.Release != cand {
		p.begin()
		cand := *p.s.Candidate
		st.Spec, st.StableSpec = &cand, nil
		if p.s.Stable != nil {
			stable := *p.s.Stable
			st.StableSpec = &stable
		}
		pol := p.pol
		st.Policy, st.Strategy = &pol, p.s.EffectiveStrategy()
		p.s.Strategy = st.Strategy
	}
	if p.s.ActionRevision > st.ActionRev && p.s.Action != "" {
		st.ActionRev = p.s.ActionRevision
		if err := p.action(p.s.Action); err != nil {
			return err
		}
	}
	errs := []error{p.leave()}
	for range 6 { // phases may advance several times in one tick (ready -> shift)
		phase := st.Phase
		var err error
		switch phase {
		case PhaseStarting:
			err = p.starting()
		case PhaseReady:
			err = p.ready()
		case PhaseReleasing:
			err = p.releasing()
		case PhaseWatching:
			err = p.watching()
		case PhasePaused:
			err = p.keepBoth()
		default: // terminal
			err = p.settled()
		}
		if err != nil {
			errs = append(errs, err)
		}
		if st.Phase == phase {
			break
		}
	}
	return errors.Join(errs...)
}

func (p *pass) begin() {
	p.m.stopJobs(p.s.ID(), p.s.Candidate.ReleaseID) // an older release's command
	st := p.st
	stable := ""
	if p.s.Stable != nil {
		stable = p.s.Stable.ReleaseID
	}
	if st.Stable != "" && st.Stable != stable {
		st.Previous = st.Stable
	}
	serving := maps.Clone(st.Weights)
	*st = State{Service: st.Service, Stable: stable, Previous: st.Previous, WarmUntil: st.WarmUntil, Seq: st.Seq,
		ActionRev: st.ActionRev, Release: p.s.Candidate.ReleaseID, Phase: PhaseStarting, Started: p.now, PhaseSince: p.now}
	if stable != "" {
		st.Weights = map[string]int{stable: 100}
	} else {
		st.Weights = map[string]int{}
	}
	if stable != "" && !p.recreates() { // those stop before the next one starts
		for _, o := range p.have {
			if rel := o.Labels[LabelRelease]; o.Running && !containsStr([]string{stable, st.Release, st.Previous}, rel) && !containsStr(st.Leaving, rel) {
				st.Leaving = append(st.Leaving, rel)
			}
		}
		slices.Sort(st.Leaving)
		for _, rel := range st.Leaving {
			if serving[rel] > 0 {
				st.Weights = serving // until stable is ready to take it back
			}
		}
	}
	_ = p.prune(append([]string{stable, st.Release, st.Previous}, st.Leaving...)...)
	p.emit(KindStarted, fmt.Sprintf("releasing %s (%s) over %s", st.Release, p.s.Candidate.Container.Image,
		orNone(stable)), nil)
}

// leaving reports whether a replaced release still has traffic.
func (p *pass) leaving() bool {
	for _, rel := range p.st.Leaving {
		if p.st.Weights[rel] > 0 {
			return true
		}
	}
	return false
}

// leave hands the traffic of replaced releases to stable once it is ready, and
// removes them on a later pass, when the proxy has long stopped sending them any.
func (p *pass) leave() error {
	st := p.st
	if len(st.Leaving) == 0 {
		return nil
	}
	var err error
	if p.leaving() && p.s.Stable != nil {
		n := p.s.ReplicaCount()
		err = p.ensure(*p.s.Stable, n)
		if p.healthy(p.s.Stable.ReleaseID, n) {
			st.Weights = map[string]int{p.s.Stable.ReleaseID: 100}
		}
	}
	switch {
	case p.leaving():
		st.LeaveAt = time.Time{}
		return err
	case st.LeaveAt.IsZero():
		st.LeaveAt = p.now.Add(p.drain())
		return err
	case p.now.Before(st.LeaveAt):
		return err
	}
	var keep []string
	for _, o := range p.have {
		if rel := o.Labels[LabelRelease]; !containsStr(st.Leaving, rel) {
			keep = append(keep, rel)
		}
	}
	err = errors.Join(err, p.prune(keep...))
	for _, o := range p.have {
		if containsStr(st.Leaving, o.Labels[LabelRelease]) {
			return err // still stopping
		}
	}
	st.Leaving, st.LeaveAt = nil, time.Time{}
	return err
}

func orNone(s string) string {
	if s == "" {
		return "nothing (first deploy)"
	}
	return s
}

func (p *pass) setPhase(phase string) {
	p.st.Phase, p.st.PhaseSince = phase, p.now
}

// candidateReplicas is how many candidate replicas should run now.
func (p *pass) candidateReplicas() int {
	if p.s.EffectiveStrategy() == plan.StrategyRolling && p.st.Stable != "" && !terminal(p.st.Phase) && p.st.Phase != PhaseWatching {
		return min(p.st.Rolled+1, p.s.ReplicaCount())
	}
	return p.s.ReplicaCount()
}

func (p *pass) starting() error {
	st := p.st
	if p.recreates() && !st.Recreated {
		if ok, err := p.alone(st.Release); !ok {
			return err
		}
		st.Recreated, st.PhaseSince = true, p.now // the time to get ready begins now
		st.Weights = map[string]int{}
	}
	n := p.candidateReplicas()
	err := p.ensure(*p.s.Candidate, n)
	if p.healthy(st.Release, n) {
		st.ReadyPasses++
	} else {
		st.ReadyPasses = 0
	}
	if st.ReadyPasses >= max(p.pol.ReadyPasses, 1) {
		p.setPhase(PhaseReady)
		return err
	}
	if done, kerr := p.keeperStarting(); done {
		return errors.Join(err, kerr)
	}
	if p.now.Sub(p.m.dataSince(st.PhaseSince)) > p.pol.ReadyTimeout.D() {
		return errors.Join(err, p.fail(fmt.Sprintf("candidate %s never became ready within %s", st.Release, p.pol.ReadyTimeout.D())))
	}
	return err
}

func (p *pass) ready() error {
	st := p.st
	if len(p.s.Candidate.ReleaseCommand) > 0 && st.Cmd != cmdDone {
		if p.strays > 0 {
			return nil
		}
		key := p.s.ID() + "/" + st.Release
		switch st.Cmd {
		case "":
			if p.m.Jobs == nil {
				return p.fail("the release command cannot run: no job runner")
			}
			ch := make(chan jobResult, 1)
			c := p.s.Candidate.Container
			job := ContainerJob(c, p.s.Candidate.ReleaseCommand)
			job.Labels = map[string]string{LabelCommand: key}
			job.MemoryMB, job.CPUs = c.MemoryMB, c.CPUs // or it could starve the apps beside it
			// Stopped by its timeout, an abort, a failure or a newer release, not by this pass ending.
			ctx, cancel := context.WithCancel(context.WithoutCancel(p.ctx))
			p.m.jobs[key] = &releaseJob{done: ch, cancel: cancel}
			go func() {
				code, err := p.m.Jobs.RunJob(ctx, job, nil, io.Discard, io.Discard)
				ch <- jobResult{code, err}
			}()
			st.Cmd, st.CmdSince = cmdRunning, p.now
			return nil
		case cmdRunning:
			j, ok := p.m.jobs[key]
			if !ok {
				return p.fail("the agent restarted while the release command ran. Nobody saw how the command ended, and it no longer runs, so the release stops here")
			}
			select {
			case r := <-j.done:
				delete(p.m.jobs, key)
				if r.err != nil {
					return p.fail(fmt.Sprintf("release command: %v", r.err))
				}
				if r.code != 0 {
					why := fmt.Sprintf("release command %q exited with %d", strings.Join(p.s.Candidate.ReleaseCommand, " "), r.code)
					if mb := p.s.Candidate.Container.MemoryMB; r.code == 137 && mb > 0 { // killed
						why += fmt.Sprintf("; it probably needs more than the service's %d MB of memory", mb)
					}
					return p.fail(why)
				}
				st.Cmd = cmdDone
			default: // asked last: it may have ended in time, while the release was paused
				if p.now.Sub(st.CmdSince) > p.commandTimeout() {
					j.cancel()
					delete(p.m.jobs, key)
					return p.fail(fmt.Sprintf("release command %q timed out after %s and was stopped",
						strings.Join(p.s.Candidate.ReleaseCommand, " "), p.commandTimeout()))
				}
				return nil
			}
		}
	}
	if hold, err := p.keeperBeforeSwitch(); hold {
		return err
	}
	if p.leaving() && p.s.EffectiveStrategy() != plan.StrategyBlueGreen {
		// It shares the traffic with stable, which is not ready to take any.
		if !st.StableDown && p.now.Sub(p.m.dataSince(st.PhaseSince)) > p.pol.ReadyTimeout.D() {
			st.StableDown = true
			p.emit(KindStableUnhealthy, fmt.Sprintf("stable %s has no healthy replica; the release is held and traffic stays on what serves", st.Stable), nil)
		}
		return nil
	}
	if !p.healthy(st.Release, p.candidateReplicas()) {
		// It was when this phase began; the release command can take minutes.
		st.ReadyPasses = 0
		p.setPhase(PhaseStarting)
		return nil
	}
	return p.shift()
}

// shift moves the first traffic to the candidate.
func (p *pass) shift() error {
	st, cand := p.st, p.st.Release
	switch {
	case st.Stable == "" || p.recreates():
		st.Weights = map[string]int{cand: 100}
		p.setPhase(PhasePromoted)
		st.Previous, st.WarmUntil = st.Stable, p.now
		msg := "first release: live because it is ready, there is nothing to compare it with"
		if st.Stable != "" {
			msg = "made again: live because it is ready"
		}
		p.emit(KindPromoted, msg, nil)
		return nil
	case p.s.EffectiveStrategy() == plan.StrategyBlueGreen:
		st.Weights = map[string]int{cand: 100}
		st.WarmUntil = p.now.Add(p.pol.BlueGreenHold.D())
		p.setPhase(PhaseWatching)
		st.StepSince = p.now
		p.emit(KindStep, fmt.Sprintf("blue-green: 100%% to %s; %s kept warm until %s", cand, st.Stable,
			st.WarmUntil.UTC().Format(time.RFC3339)), map[string]float64{"weight": 100})
		return nil
	case p.s.EffectiveStrategy() == plan.StrategyRolling:
		st.Rolled = 1
		st.RollStop = true
		p.rollingWeights()
		p.setPhase(PhaseReleasing)
		st.StepSince = p.now
		p.emit(KindStep, fmt.Sprintf("rolling: replica 1 of %d on %s", p.s.ReplicaCount(), cand),
			map[string]float64{"replicas": 1})
		return nil
	default: // canary
		st.Step = 0
		p.canaryWeights()
		p.setPhase(PhaseReleasing)
		st.StepSince = p.now
		w := p.st.Weights[cand]
		p.emit(KindStep, fmt.Sprintf("canary: %d%% to %s", w, cand), map[string]float64{"weight": float64(w)})
		return nil
	}
}

func (p *pass) canaryWeights() {
	steps := p.pol.CanarySteps
	if len(steps) == 0 {
		steps = []int{100}
	}
	p.st.Step = min(p.st.Step, len(steps)-1)
	w := steps[p.st.Step]
	if p.st.Step == len(steps)-1 {
		w = 100
	}
	p.st.Weights = map[string]int{p.st.Release: w}
	if w < 100 {
		p.st.Weights[p.st.Stable] = 100 - w
	}
}

func (p *pass) rollingWeights() {
	n, k := p.s.ReplicaCount(), p.st.Rolled
	p.st.Weights = map[string]int{p.st.Release: k}
	if n-k > 0 {
		p.st.Weights[p.st.Stable] = n - k
	}
}

// keepBoth keeps the containers of both versions as they are (paused).
func (p *pass) keepBoth() error {
	var errs []error
	if p.st.Stable != "" && p.s.Stable != nil && p.st.Weights[p.st.Stable] > 0 {
		from, to := p.stableRange()
		errs = append(errs, p.ensureRange(*p.s.Stable, from, to))
	}
	if p.recreates() && !p.st.Recreated {
		return errors.Join(errs...) // the old version still has its turn
	}
	errs = append(errs, p.ensure(*p.s.Candidate, p.candidateReplicas()))
	return errors.Join(errs...)
}

func (p *pass) stats(since time.Time) (stable, cand metrics.Stats) {
	if p.st.Stable != "" {
		stable = p.m.Metrics.Stats(Upstreams(p.s, p.st.Stable), since)
	}
	return stable, p.m.Metrics.Stats(Upstreams(p.s, p.st.Release), since)
}

func numbers(stable, cand metrics.Stats, extra map[string]float64) map[string]float64 {
	n := map[string]float64{
		"candidate_requests": float64(cand.Requests), "candidate_error_rate": cand.ErrorRate,
		"candidate_p95_ms": float64(cand.P95.Milliseconds()),
		"stable_requests":  float64(stable.Requests), "stable_error_rate": stable.ErrorRate,
		"stable_p95_ms": float64(stable.P95.Milliseconds()),
	}
	maps.Copy(n, extra)
	return n
}

// promoteWhenReady promotes on the owner's request once every candidate
// replica is ready; until then traffic stays as it is.
func (p *pass) promoteWhenReady() error {
	n := p.s.ReplicaCount()
	err := p.ensure(*p.s.Candidate, n)
	if !p.healthy(p.st.Release, n) {
		return err
	}
	return errors.Join(err, p.promote("promoted manually by the owner", nil))
}

func (p *pass) releasing() error {
	st := p.st
	if st.PromoteWanted {
		return p.promoteWhenReady()
	}
	// Stable must be able to take traffic back before the release goes on.
	from, to := p.stableRange()
	if st.Stable != "" && p.s.Stable != nil && from <= to && !p.anyHealthy(st.Stable, from, to) {
		if !st.StableDown {
			st.StableDown = true
			p.emit(KindStableUnhealthy, fmt.Sprintf("stable %s has no healthy replica; the release is held and traffic stays on what serves", st.Stable), nil)
		}
		_ = p.ensureRange(*p.s.Stable, from, to)
		_, cand := p.stats(st.StepSince)
		if v := Judge(p.pol, metrics.Stats{}, cand, p.now.Sub(st.StepSince)); v.Decision == Breach && st.Pending == "" {
			st.Pending = v.Reason
		}
		return nil
	}
	if st.StableDown {
		st.StableDown = false
		p.emit(KindStableRecovered, fmt.Sprintf("stable %s serves again", st.Stable), nil)
		if st.Pending != "" {
			return p.rollback(PhaseRolledBack, "rolled back once stable recovered: "+st.Pending, nil)
		}
		st.StepSince = p.now // the outage window says nothing about the candidate
	}

	// The hold runs from the step's start; the traffic it is judged on, from
	// when this agent began collecting it (metrics start empty on a restart).
	since := p.m.dataSince(st.StepSince)
	stable, cand := p.stats(since)
	waited := p.now.Sub(since)
	held := p.now.Sub(st.StepSince)
	v := Judge(p.pol, stable, cand, waited)
	if v.Decision == Breach {
		return p.rollback(PhaseRolledBack, v.Reason, numbers(stable, cand, map[string]float64{"weight": float64(st.Weights[st.Release])}))
	}
	if down, why := p.candidateDown(); why != "" {
		return p.rollback(PhaseRolledBack, why, numbers(stable, cand, nil))
	} else if down {
		return nil
	}
	if why := p.testRequests(cand); why != "" {
		return p.rollback(PhaseRolledBack, why, numbers(stable, cand, nil))
	}
	if p.s.EffectiveStrategy() == plan.StrategyRolling {
		return p.rolling()
	}
	if held < p.pol.StepHold.D() {
		return nil
	}
	switch {
	case v.Decision == PromoteOnHealth:
		p.emit(KindLowTraffic, v.Reason, numbers(stable, cand, nil))
	case v.Decision == Continue && cand.Requests >= p.pol.MinRequests:
	case v.Decision == Continue && waited >= p.pol.LowTrafficWait.D():
		p.emit(KindLowTraffic, fmt.Sprintf("%d requests in %s, fewer than the %d wanted; going on with what there is",
			cand.Requests, waited.Round(time.Second), p.pol.MinRequests), numbers(stable, cand, nil))
	default:
		return nil
	}
	st.Step++
	st.StepSince = p.now
	p.canaryWeights()
	w := st.Weights[st.Release]
	if w >= 100 {
		p.setPhase(PhaseWatching)
		p.emit(KindStep, fmt.Sprintf("canary: 100%% to %s; watching for %s", st.Release, p.pol.Watch.D()),
			numbers(stable, cand, map[string]float64{"weight": 100}))
		return nil
	}
	p.emit(KindStep, fmt.Sprintf("canary: %d%% to %s (%s)", w, st.Release, v.Reason),
		numbers(stable, cand, map[string]float64{"weight": float64(w)}))
	return nil
}

// stableRange is which stable replicas should still run (1-based, inclusive):
// rolling has already stopped replicas 1..Rolled (except one pending a stop).
func (p *pass) stableRange() (from, to int) {
	if p.s.EffectiveStrategy() == plan.StrategyRolling {
		from = p.st.Rolled + 1
		if p.st.RollStop {
			from = p.st.Rolled
		}
		return max(from, 1), p.s.ReplicaCount()
	}
	return 1, p.s.ReplicaCount()
}

// rolling replaces stable replicas one at a time: start candidate k+1, wait until
// it is ready, give it its share, then stop stable replica k+1 once the drain has
// passed (the proxy has the new weights and its requests have finished).
func (p *pass) rolling() error {
	st, n := p.st, p.s.ReplicaCount()
	if st.RollStop {
		if p.now.Before(st.StepSince.Add(p.drain())) {
			return nil
		}
		st.RollStop = false
		return p.stop(st.Stable, st.Rolled)
	}
	if st.Rolled >= n {
		st.Weights = map[string]int{st.Release: 100}
		p.setPhase(PhaseWatching)
		st.StepSince = p.now
		p.emit(KindStep, fmt.Sprintf("rolling: all %d replicas on %s; watching for %s", n, st.Release, p.pol.Watch.D()),
			map[string]float64{"replicas": float64(n)})
		return nil
	}
	next := st.Rolled + 1
	err := p.ensure(*p.s.Candidate, next)
	if !p.healthy(st.Release, next) {
		st.ReadyPasses = 0
		if p.now.Sub(p.m.dataSince(st.StepSince)) > p.pol.ReadyTimeout.D() {
			return errors.Join(err, p.rollback(PhaseFailed, fmt.Sprintf("replica %d of %s never became ready within %s", next, st.Release, p.pol.ReadyTimeout.D()), nil))
		}
		return err
	}
	st.ReadyPasses++
	if st.ReadyPasses < max(p.pol.ReadyPasses, 1) {
		return err
	}
	st.ReadyPasses = 0
	st.Rolled = next
	st.RollStop = true
	st.StepSince = p.now
	p.rollingWeights()
	p.emit(KindStep, fmt.Sprintf("rolling: replica %d of %d on %s", next, n, st.Release), map[string]float64{"replicas": float64(next)})
	return err
}

func (p *pass) watching() error {
	st := p.st
	if hold, err := p.keeperAfterSwitch(); hold {
		return err
	}
	if st.PromoteWanted {
		return p.promoteWhenReady()
	}
	// Stable's baseline is its traffic since the release started; the candidate's
	// is the watch window.
	var stable metrics.Stats
	if st.Stable != "" {
		stable = p.m.Metrics.Stats(Upstreams(p.s, st.Stable), st.Started)
	}
	since := p.m.dataSince(st.PhaseSince)
	cand := p.m.Metrics.Stats(Upstreams(p.s, st.Release), since)
	if v := Judge(p.pol, stable, cand, p.now.Sub(since)); v.Decision == Breach {
		return p.rollback(PhaseRolledBack, "with all traffic: "+v.Reason, numbers(stable, cand, map[string]float64{"weight": 100}))
	}
	// Rolling has stopped stable by now. Where it is kept warm and down too, the
	// release did not break it.
	if p.s.EffectiveStrategy() == plan.StrategyRolling || p.anyHealthy(st.Stable, 1, p.s.ReplicaCount()) {
		if down, why := p.candidateDown(); why != "" {
			return p.rollback(PhaseRolledBack, "with all traffic: "+why, numbers(stable, cand, map[string]float64{"weight": 100}))
		} else if down {
			return nil // Docker restarts it; starting it here would hide that it keeps crashing
		}
	}
	if why := p.testRequests(cand); why != "" {
		return p.rollback(PhaseRolledBack, "with all traffic: "+why, numbers(stable, cand, map[string]float64{"weight": 100}))
	}
	watched := p.now.Sub(since) // not while the agent was away
	if watched < p.pol.Watch.D() {
		return p.keepWatching()
	}
	if !p.healthy(st.Release, p.s.ReplicaCount()) {
		if watched < p.pol.Watch.D()+p.pol.ReadyTimeout.D() {
			return p.keepWatching()
		}
		return p.rollback(PhaseRolledBack, fmt.Sprintf("with all traffic: not every copy of the new version was healthy within %s of the watch's end",
			p.pol.ReadyTimeout.D()), numbers(stable, cand, map[string]float64{"weight": 100}))
	}
	if cand.Requests < p.pol.MinRequests {
		p.emit(KindLowTraffic, fmt.Sprintf("watched %s with all traffic and %d requests, fewer than the %d wanted; going on because its health checks pass",
			p.pol.Watch.D(), cand.Requests, p.pol.MinRequests), numbers(stable, cand, nil))
	}
	return p.promote(fmt.Sprintf("watched %s with all traffic: %.1f%% server errors, 95%% answered within %s, %d requests",
		p.pol.Watch.D(), cand.ErrorRate*100, cand.P95.Round(time.Millisecond), cand.Requests), numbers(stable, cand, nil))
}

// keepWatching keeps the candidate fully up and stable warm for a rollback.
func (p *pass) keepWatching() error {
	errs := []error{p.ensure(*p.s.Candidate, p.s.ReplicaCount())}
	if p.s.Stable != nil && p.s.EffectiveStrategy() != plan.StrategyRolling {
		errs = append(errs, p.ensure(*p.s.Stable, p.s.ReplicaCount()))
	}
	return errors.Join(errs...)
}

func (p *pass) promote(msg string, nums map[string]float64) error {
	st := p.st
	st.Weights = map[string]int{st.Release: 100}
	if p.s.EffectiveStrategy() != plan.StrategyBlueGreen || st.WarmUntil.Before(p.now) {
		st.WarmUntil = p.now.Add(p.drain()) // in-flight requests finish on the old version
	}
	st.Previous = st.Stable
	p.setPhase(PhasePromoted)
	p.emit(KindPromoted, msg, nums)
	return p.settled()
}

// rollback ends the release on stable: all traffic goes back to stable and the
// candidate stops (kept) as soon as every stable replica is ready; until then
// traffic stays where it is (see switchBack).
func (p *pass) rollback(phase, reason string, nums map[string]float64) error {
	p.m.stopJobs(p.s.ID(), "") // a release command still running is stopped
	p.setPhase(phase)
	kind := KindRolledBack
	if phase == PhaseFailed {
		kind = KindFailed
	}
	p.emit(kind, reason, nums)
	return p.switchBack()
}

// switchBack moves traffic to stable once it is ready, then, on a later pass
// once the drain has passed, stops the candidate. Stopping it in the pass that
// moves the weights would cut requests the proxy still sends it.
func (p *pass) switchBack() error {
	st := p.st
	if st.Stable == "" || p.s.Stable == nil {
		st.Weights = map[string]int{}
		return p.stop(st.Release, 0)
	}
	if p.recreates() {
		if ok, err := p.alone(st.Stable); !ok {
			return err
		}
	}
	n := p.s.ReplicaCount()
	err := p.ensure(*p.s.Stable, n)
	switched := st.Weights[st.Release] == 0 && st.Weights[st.Stable] == 100
	if !switched {
		if !p.healthy(st.Stable, n) {
			return err
		}
		st.Weights = map[string]int{st.Stable: 100}
		st.SwitchedBack = p.now
		return err
	}
	if p.now.Before(st.SwitchedBack.Add(p.drain())) {
		return err
	}
	return errors.Join(err, p.stop(st.Release, 0))
}

func (p *pass) fail(reason string) error { return p.rollback(PhaseFailed, reason, nil) }

// settled keeps a finished release's outcome in place until the server sends the
// next plan.
func (p *pass) settled() error {
	st := p.st
	switch st.Phase {
	case PhasePromoted:
		errs := []error{p.ensure(*p.s.Candidate, p.s.ReplicaCount())}
		if st.Stable != "" && !p.now.Before(st.WarmUntil) {
			errs = append(errs, p.stop(st.Stable, 0))
		}
		st.Weights = map[string]int{st.Release: 100}
		return errors.Join(errs...)
	default: // rolled back, aborted or failed: stable serves
		return p.switchBack()
	}
}

// action applies a manual control once.
func (p *pass) action(a string) error {
	st := p.st
	if terminal(st.Phase) {
		return nil
	}
	switch a {
	case plan.ActionPause:
		if st.Phase != PhasePaused {
			st.PausedOf = st.Phase
			p.setPhase(PhasePaused)
			p.emit(KindPaused, "paused by the owner", nil)
		}
	case plan.ActionResume:
		if st.Phase == PhasePaused {
			p.setPhase(st.PausedOf)
			st.PausedOf = ""
			st.StepSince, st.KeeperSince = p.now, time.Time{} // the hold and the keeper's time start again
			p.emit(KindResumed, "resumed by the owner", nil)
		}
	case plan.ActionPromote:
		if st.Phase == PhasePaused {
			p.setPhase(st.PausedOf)
			st.PausedOf, st.KeeperSince = "", time.Time{}
		}
		st.PromoteWanted = true
		if st.Phase == PhaseReleasing || st.Phase == PhaseWatching {
			if err := p.promoteWhenReady(); err != nil || terminal(st.Phase) {
				return err
			}
		}
		p.emit(KindStep, fmt.Sprintf("promote requested by the owner: %s takes all traffic once its %d replica(s) are ready",
			st.Release, p.s.ReplicaCount()), nil)
	case plan.ActionAbort:
		return p.rollback(PhaseAborted, "aborted by the owner", nil)
	}
	return nil
}

// ContainerJob is a one-off job that sees what container c sees: its image,
// env, networks and volumes (a release command, a cron job).
func ContainerJob(c plan.Container, cmd []string) runtime.Job {
	job := runtime.Job{Image: c.Image, Cmd: cmd, Env: c.Env}
	if len(c.Networks) > 0 {
		job.Network, job.Networks = c.Networks[0], slices.Clone(c.Networks[1:])
	}
	for _, m := range c.Volumes {
		b := m.Source + ":" + m.Target
		if m.ReadOnly {
			b += ":ro"
		}
		job.Binds = append(job.Binds, b)
	}
	return job
}
