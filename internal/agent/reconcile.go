package agent

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Labels the agent puts on every container it owns. Containers without
// LabelManaged=true are never stopped, removed or recreated.
const (
	LabelManaged = "art.zyphron.managed"
	// LabelSystem marks bootstrap components from system.yaml.
	LabelSystem  = "art.zyphron.system"
	LabelService = "art.zyphron.service"
	LabelSpec    = "art.zyphron.spec"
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
}

// DefaultOptions are used by Reconcile.
var DefaultOptions = Options{HealthTimeout: 60 * time.Second, PollEvery: time.Second, StopTimeout: 30 * time.Second}

// Reconcile makes the host match p using DefaultOptions.
func Reconcile(ctx context.Context, rt runtime.Runtime, p plan.Plan) Result {
	return ReconcileWith(ctx, rt, p, DefaultOptions)
}

// ReconcileWith makes the host match p. A failure in one service never stops the
// others, and a replacement only removes the old container once the new one is
// healthy.
func ReconcileWith(ctx context.Context, rt runtime.Runtime, p plan.Plan, o Options) Result {
	res := Result{Errors: map[string]error{}}
	fail := func(key string, err error) { res.Errors[key] = err }

	for _, n := range networks(p) {
		if err := rt.EnsureNetwork(ctx, n); err != nil {
			fail("network:"+n, err)
		}
	}
	observed, err := rt.List(ctx)
	if err != nil {
		fail("list", err)
		return res
	}
	byService := map[string][]runtime.Observed{}
	for _, obs := range observed {
		if obs.Labels[LabelManaged] == "true" && obs.Labels[LabelService] != "" {
			byService[obs.Labels[LabelService]] = append(byService[obs.Labels[LabelService]], obs)
		}
	}

	wanted := map[string]bool{}
	for _, c := range p.Containers {
		wanted[c.Service] = true
		action, err := reconcileOne(ctx, rt, c, byService[c.Service], o)
		if err != nil {
			fail(c.Service, err)
			continue
		}
		switch action {
		case "started":
			res.Started = append(res.Started, c.Service)
		case "replaced":
			res.Replaced = append(res.Replaced, c.Service)
		}
	}

	for svc, list := range byService {
		if wanted[svc] {
			continue
		}
		var errs []error
		for _, obs := range list {
			if err := stopAndRemove(ctx, rt, obs.ID, o); err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			fail(svc, fmt.Errorf("remove: %v", errs))
			continue
		}
		res.Removed = append(res.Removed, svc)
	}
	slices.Sort(res.Removed)
	return res
}

// reconcileOne returns "", "started" or "replaced".
func reconcileOne(ctx context.Context, rt runtime.Runtime, c plan.Container, existing []runtime.Observed, o Options) (string, error) {
	hash := c.SpecHash()
	var match *runtime.Observed
	var others []runtime.Observed
	for i := range existing {
		if existing[i].Labels[LabelSpec] == hash && match == nil {
			match = &existing[i]
			continue
		}
		others = append(others, existing[i])
	}

	if match != nil {
		if !match.Running {
			if err := rt.Start(ctx, match.ID); err != nil {
				return "", err
			}
		}
		// Leftovers from an interrupted replacement go once the match runs.
		for _, old := range others {
			if err := stopAndRemove(ctx, rt, old.ID, o); err != nil {
				return "", err
			}
		}
		return "", nil
	}

	if err := rt.Pull(ctx, c.Image); err != nil {
		return "", err
	}
	spec := c
	spec.Name = fmt.Sprintf("%s-%s", c.Name, hash[:8])
	labels := map[string]string{LabelManaged: "true", LabelService: c.Service, LabelSpec: hash}
	if c.System {
		labels[LabelSystem] = "true"
	}
	id, err := rt.Create(ctx, spec, labels)
	if err != nil {
		return "", err
	}
	if err := rt.Start(ctx, id); err != nil {
		_ = rt.Remove(ctx, id)
		return "", err
	}
	if err := waitHealthy(ctx, rt, id, o); err != nil {
		_ = stopAndRemove(ctx, rt, id, o)
		return "", err
	}
	for _, old := range others {
		if err := stopAndRemove(ctx, rt, old.ID, o); err != nil {
			return "", err
		}
	}
	if len(others) > 0 {
		return "replaced", nil
	}
	return "started", nil
}

func waitHealthy(ctx context.Context, rt runtime.Runtime, id string, o Options) error {
	deadline := time.Now().Add(o.HealthTimeout)
	for {
		ok, err := rt.Healthy(ctx, id)
		if err == nil && ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container %s did not become healthy within %s", id, o.HealthTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(o.PollEvery):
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
	for _, n := range p.Networks {
		add(n)
	}
	for _, c := range p.Containers {
		for _, n := range c.Networks {
			add(n)
		}
	}
	return out
}
