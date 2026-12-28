package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// warming keeps visitors from a copy that joins others of its version until it
// has been ready once. After that Caddy's health checks and the caretaker look
// after it: a copy is not taken out here for one bad answer.
type warming struct {
	rt    runtime.Runtime
	probe release.Prober // nil: container health only
	ready map[string]bool
}

// leaveOut removes from running the copies that are still starting, as long as
// another copy of the same version can take the requests.
func (w *warming) leaveOut(ctx context.Context, services map[string]plan.Service, obs []runtime.Observed, running map[string]bool) {
	if w.ready == nil {
		w.ready = map[string]bool{}
	}
	versions, there := map[string][]runtime.Observed{}, map[string]bool{}
	for _, o := range obs {
		if running[o.Name] {
			there[o.ID] = true
			key := o.Labels[LabelService] + " " + o.Labels[LabelRelease]
			versions[key] = append(versions[key], o)
		}
	}
	for id := range w.ready {
		if !there[id] {
			delete(w.ready, id) // stopped: it warms up again
		}
	}
	for _, vs := range versions {
		s, ok := services[vs[0].Labels[LabelService]]
		if !ok || s.Port == 0 {
			continue
		}
		if len(vs) == 1 {
			// Nobody else can answer; and it is no newcomer once others join it.
			w.ready[vs[0].ID] = true
			continue
		}
		var cold []string
		for _, o := range vs {
			if !w.ready[o.ID] && !w.check(ctx, s, o) {
				cold = append(cold, o.Name)
			}
		}
		if len(cold) < len(vs) {
			for _, name := range cold {
				running[name] = false
			}
		}
	}
}

func (w *warming) check(ctx context.Context, s plan.Service, o runtime.Observed) bool {
	ok, err := w.rt.Healthy(ctx, o.ID)
	if err != nil || !ok {
		return false
	}
	if w.probe != nil {
		path := s.HealthPath
		if path == "" {
			path = "/"
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if code, err := w.probe.Probe(ctx, fmt.Sprintf("%s:%d", o.Name, s.Port), path); err != nil || code <= 0 || code >= 500 {
			return false
		}
	}
	w.ready[o.ID] = true
	return true
}
