package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Labels the agent puts on every container it owns (see runtime/labels.go).
const (
	LabelManaged = runtime.LabelManaged
	LabelSystem  = runtime.LabelSystem
	LabelService = runtime.LabelService
	LabelSpec    = runtime.LabelSpec
)

// Result summarises one reconcile pass, by service name.
type Result struct {
	Started  []string         `json:"started,omitempty"`
	Replaced []string         `json:"replaced,omitempty"`
	Removed  []string         `json:"removed,omitempty"`
	Errors   map[string]error `json:"-"`
}

// Options tunes how long the reconciler waits for containers.
type Options struct {
	HealthTimeout time.Duration // how long a new container has to become healthy
	PollEvery     time.Duration // health polling interval
	StopTimeout   time.Duration // grace period when stopping a container
	// Settle is how long a new container must stay healthy before the old one is
	// retired. It catches images that start and then crash (no health check).
	Settle time.Duration
	// Drain is how long retired containers keep running after the proxy stops
	// sending them new requests, so in-flight requests finish.
	Drain      time.Duration
	BackoffMin time.Duration // first retry delay for a failing service (default 1 min)
	BackoffMax time.Duration // retry delay ceiling (default 30 min)
}

// pullTimeout bounds one image pull; the layers it got are kept for the retry.
const pullTimeout = 15 * time.Minute

// DefaultOptions are used by Reconcile.
var DefaultOptions = Options{HealthTimeout: 60 * time.Second, PollEvery: time.Second, StopTimeout: 30 * time.Second,
	Settle: 10 * time.Second, Drain: 5 * time.Second, BackoffMin: time.Minute, BackoffMax: 30 * time.Minute}

// PassOptions shapes one reconcile pass.
type PassOptions struct {
	// SystemOnly limits the pass to system components: used while there is no
	// server plan, so a missing or unreadable state file never removes apps.
	SystemOnly bool
	// BeforeRetire runs after new containers are healthy and before any old one
	// is stopped (the agent updates Caddy here). If it fails, nothing is retired.
	BeforeRetire func(context.Context) error
	// Join are further networks, by service, that a container created in this
	// pass starts on. They are not part of its spec: a new project's network
	// must not recreate Caddy.
	Join map[string][]string
	// Keep are services left exactly as they are, in the plan or not.
	Keep []string
}

type failure struct {
	hash  string
	n     int
	until time.Time
	err   error
}

// Reconciler makes the host match a plan, remembering failures between passes so
// a broken service is retried with backoff instead of every pass.
type Reconciler struct {
	rt       runtime.Runtime
	o        Options
	now      func() time.Time
	failures map[string]failure
	starts   runtime.StartFailures
}

// NewReconciler returns a Reconciler; zero Options fields take DefaultOptions.
func NewReconciler(rt runtime.Runtime, o Options) *Reconciler {
	d := DefaultOptions
	if o.HealthTimeout == 0 {
		o.HealthTimeout = d.HealthTimeout
	}
	if o.PollEvery == 0 {
		o.PollEvery = d.PollEvery
	}
	if o.StopTimeout == 0 {
		o.StopTimeout = d.StopTimeout
	}
	if o.BackoffMin == 0 {
		o.BackoffMin = d.BackoffMin
	}
	if o.BackoffMax == 0 {
		o.BackoffMax = d.BackoffMax
	}
	return &Reconciler{rt: rt, o: o, now: time.Now, failures: map[string]failure{}}
}

// Reconcile makes the host match p using DefaultOptions.
func Reconcile(ctx context.Context, rt runtime.Runtime, p plan.Plan) Result {
	return ReconcileWith(ctx, rt, p, DefaultOptions)
}

// ReconcileWith runs one pass with a fresh Reconciler.
func ReconcileWith(ctx context.Context, rt runtime.Runtime, p plan.Plan, o Options) Result {
	return NewReconciler(rt, o).Pass(ctx, p, PassOptions{})
}

// Pass makes the host match p. A failure in one service never stops the others.
// New containers start and pass health checks first; then BeforeRetire runs;
// only then are replaced and unwanted containers drained and stopped.
func (r *Reconciler) Pass(ctx context.Context, p plan.Plan, po PassOptions) Result {
	res := Result{Errors: map[string]error{}}
	fail := func(key string, err error) { res.Errors[key] = err }

	for _, n := range networks(p) {
		if err := r.rt.EnsureNetwork(ctx, n); err != nil {
			fail("network:"+n, err)
		}
	}
	observed, err := r.rt.List(ctx)
	if err != nil {
		fail("list", err)
		return res
	}
	byService := map[string][]runtime.Observed{}
	for _, obs := range observed {
		if obs.Labels[LabelManaged] != "true" || obs.Labels[LabelService] == "" {
			continue
		}
		if obs.Labels[LabelRelease] != "" {
			continue // a version container: the release machine owns it
		}
		if po.SystemOnly && obs.Labels[LabelSystem] != "true" {
			continue // without a server plan, apps are left exactly as they are
		}
		byService[obs.Labels[LabelService]] = append(byService[obs.Labels[LabelService]], obs)
	}

	type retiree struct{ service, id string }
	var retire []retiree
	wanted := map[string]bool{}
	for _, c := range p.Containers {
		if po.SystemOnly && !c.System || slices.Contains(po.Keep, c.Service) {
			continue
		}
		wanted[c.Service] = true
		hash := c.SpecHash()
		if f, ok := r.failures[c.Service]; ok && f.hash == hash && r.now().Before(f.until) {
			fail(c.Service, fmt.Errorf("%w (retry after %s)", f.err, f.until.Format(time.RFC3339)))
			continue
		}
		action, old, err := r.reconcileOne(ctx, c, hash, byService[c.Service], po.Join[c.Service])
		if err != nil {
			r.recordFailure(c, hash, err)
			fail(c.Service, err)
			continue
		}
		delete(r.failures, c.Service)
		for _, id := range old {
			retire = append(retire, retiree{c.Service, id})
		}
		switch action {
		case "started":
			res.Started = append(res.Started, c.Service)
		case "replaced":
			res.Replaced = append(res.Replaced, c.Service)
		}
	}
	removedServices := map[string]bool{}
	for svc, list := range byService {
		if wanted[svc] || slices.Contains(po.Keep, svc) {
			continue
		}
		removedServices[svc] = true
		for _, obs := range list {
			retire = append(retire, retiree{svc, obs.ID})
		}
	}
	if len(retire) == 0 {
		return res
	}
	if po.BeforeRetire != nil {
		if err := po.BeforeRetire(ctx); err != nil {
			fail("proxy", fmt.Errorf("%w; old containers kept until the proxy is updated", err))
			return res
		}
	}
	if r.o.Drain > 0 {
		sleep(ctx, r.o.Drain)
	}
	// Retiring is cleanup the host must not be left half-way through.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.o.StopTimeout+30*time.Second)
	defer cancel()
	failed := map[string]bool{}
	for _, t := range retire {
		if err := stopAndRemove(cleanup, r.rt, t.id, r.o); err != nil {
			failed[t.service] = true
			fail(t.service, fmt.Errorf("remove: %w", err))
		}
	}
	for svc := range removedServices {
		if !failed[svc] {
			res.Removed = append(res.Removed, svc)
		}
	}
	slices.Sort(res.Removed)
	return res
}

func (r *Reconciler) recordFailure(c plan.Container, hash string, err error) {
	service := c.Service
	f := r.failures[service]
	if f.hash != hash {
		f = failure{hash: hash}
	}
	d := r.o.BackoffMin << min(f.n, 10)
	if d > r.o.BackoffMax || d <= 0 {
		d = r.o.BackoffMax
	}
	if c.System {
		d = min(d, r.o.BackoffMin/4) // without Caddy every site is down: no long wait once the cause is gone
	}
	f.n++
	f.until = r.now().Add(d)
	f.err = err
	r.failures[service] = f
}

// cannotRunTwice reports why two instances of c must never run side by side.
func cannotRunTwice(c plan.Container) string {
	for _, p := range c.Ports {
		if p.Host != 0 {
			return fmt.Sprintf("it publishes host port %d", p.Host)
		}
	}
	for _, m := range c.Volumes {
		if !strings.HasPrefix(m.Source, "/") {
			return fmt.Sprintf("it uses the named volume %q", m.Source)
		}
	}
	return ""
}

// reconcileOne returns "", "started" or "replaced", and the ids of old containers
// to retire once the proxy has been updated.
func (r *Reconciler) reconcileOne(ctx context.Context, c plan.Container, hash string, existing []runtime.Observed, join []string) (string, []string, error) {
	var match *runtime.Observed
	var others []runtime.Observed
	for i := range existing {
		if existing[i].Labels[LabelSpec] == hash && match == nil {
			match = &existing[i]
			continue
		}
		others = append(others, existing[i])
	}
	ids := func(list []runtime.Observed) []string {
		out := make([]string, 0, len(list))
		for _, o := range list {
			out = append(out, o.ID)
		}
		return out
	}

	if match != nil && !match.Running {
		removed, err := r.starts.Start(ctx, r.rt, *match)
		if err != nil && !removed {
			return "", nil, err
		}
		if removed {
			match = nil // made anew below
		}
	}
	if match != nil {
		if err := runtime.Rejoin(ctx, r.rt, *match, c); err != nil {
			return "", nil, err
		}
		if len(others) == 0 {
			return "", nil, nil
		}
		// Leftover from an interrupted replacement: the old ones go only once the
		// match is proven healthy; otherwise the match goes and the old ones stay.
		if err := r.waitHealthy(ctx, match.ID); err != nil {
			r.cleanup(ctx, match.ID)
			return "", nil, fmt.Errorf("unfinished replacement never became healthy: %w", err)
		}
		return "replaced", ids(others), nil
	}

	recreate := false
	if len(others) > 0 {
		if why := cannotRunTwice(c); why != "" {
			if c.Update != plan.UpdateRecreate {
				return "", nil, fmt.Errorf("spec changed but a second instance cannot run next to the current one because %s; "+
					"set update: recreate to stop it first (a restart)", why)
			}
			recreate = true
		}
	}
	if have, err := r.rt.HasImage(ctx, c.Image); err != nil || !have {
		pull, cancel := context.WithTimeout(ctx, pullTimeout) // a registry that stalls must not hold the loop
		err := r.rt.Pull(pull, c.Image)
		cancel()
		if err != nil {
			return "", nil, err
		}
	}
	// From the old one's stop to the new one's start nothing serves: an agent
	// that is told to stop in between (a restart, its own upgrade) finishes.
	swap := ctx
	if recreate {
		if err := ctx.Err(); err != nil {
			return "", nil, err // told to stop before anything was touched
		}
		var cancel context.CancelFunc
		swap, cancel = context.WithTimeout(context.WithoutCancel(ctx), r.o.StopTimeout+30*time.Second)
		defer cancel()
		for _, old := range others {
			if err := stopAndRemove(swap, r.rt, old.ID, r.o); err != nil {
				return "", nil, err
			}
		}
		others = nil
	}
	spec := c
	spec.Name = fmt.Sprintf("%s-%s", c.Name, hash[:8])
	for _, n := range join {
		if !slices.Contains(spec.Networks, n) {
			spec.Networks = append(slices.Clone(spec.Networks), n)
		}
	}
	labels := map[string]string{LabelManaged: "true", LabelService: c.Service, LabelSpec: hash}
	if c.System {
		labels[LabelSystem] = "true"
	}
	id, err := r.rt.Create(swap, spec, labels)
	if err != nil {
		return "", nil, err
	}
	if err := r.rt.Start(swap, id); err != nil {
		r.cleanup(ctx, id)
		return "", nil, err
	}
	if err := r.waitHealthy(ctx, id); err != nil {
		// Stopped while watching the only copy there is: it stays (Caddy holds
		// the ports), and the next agent finds it.
		if ctx.Err() == nil || len(others) > 0 {
			r.cleanup(ctx, id)
		}
		return "", nil, err
	}
	if len(others) > 0 || recreate {
		return "replaced", ids(others), nil
	}
	return "started", nil, nil
}

// cleanup removes a container even when ctx was cancelled (agent shutdown).
func (r *Reconciler) cleanup(ctx context.Context, id string) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.o.StopTimeout+30*time.Second)
	defer cancel()
	_ = stopAndRemove(c, r.rt, id, r.o)
}

// waitHealthy waits until the container is healthy and stays healthy for Settle.
func (r *Reconciler) waitHealthy(ctx context.Context, id string) error {
	deadline := time.Now().Add(r.o.HealthTimeout + r.o.Settle)
	var since time.Time
	for {
		ok, err := r.rt.Healthy(ctx, id)
		switch {
		case err == nil && ok:
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) >= r.o.Settle {
				// One more check so a crash inside the window is seen.
				if ok2, err2 := r.rt.Healthy(ctx, id); err2 == nil && ok2 {
					return nil
				}
				since = time.Time{}
			}
		default:
			since = time.Time{}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container %s did not stay healthy for %s within %s", id, r.o.Settle, r.o.HealthTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.o.PollEvery):
		}
	}
}

func stopAndRemove(ctx context.Context, rt runtime.Runtime, id string, o Options) error {
	if err := rt.Stop(ctx, id, o.StopTimeout); err != nil {
		return err
	}
	return rt.Remove(ctx, id)
}

func networks(p plan.Plan) []string {
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, n := range append(slices.Clone(p.Networks), p.ProjectNetworks...) {
		add(n)
	}
	for _, c := range p.Containers {
		for _, n := range c.Networks {
			add(n)
		}
	}
	return out
}
