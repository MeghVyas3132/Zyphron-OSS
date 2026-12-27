package agent

import (
	"maps"
	"slices"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// LabelRelease marks a version container of a plan service (owned by the
// release machine).
const LabelRelease = release.LabelRelease

func versionContainers(s plan.Service, v plan.Version) []plan.Container {
	return release.VersionContainers(s, v)
}

func versionLabels(s plan.Service, v plan.Version) map[string]string {
	return release.VersionLabels(s, v)
}

// expandUpstreams replaces each upstream that names a plan service with one
// upstream per running version container, dialled by container name. weights is
// service id -> release id -> weight; a version's weight is split evenly across
// its running replicas (the remainder goes to the first ones). Versions at
// weight 0 and stopped containers get no upstream. Upstreams naming plain
// containers pass through unchanged.
func expandUpstreams(r plan.Route, services map[string]plan.Service, running map[string]bool,
	weights map[string]map[string]int) []plan.Upstream {
	var out []plan.Upstream
	for _, u := range r.Upstreams {
		s, ok := services[u.Service]
		if !ok {
			out = append(out, u)
			continue
		}
		// Whatever has traffic, in the plan or not: a release that was just
		// replaced serves until its traffic has moved.
		for _, rel := range slices.Sorted(maps.Keys(weights[u.Service])) {
			w := weights[u.Service][rel]
			if w <= 0 {
				continue
			}
			var up []string
			for _, c := range versionContainers(s, plan.Version{ReleaseID: rel}) {
				if running[c.Name] {
					up = append(up, c.Name)
				}
			}
			for i, name := range up {
				share := w / len(up)
				if i < w%len(up) {
					share++
				}
				if share > 0 {
					out = append(out, plan.Upstream{Service: name, Port: s.Port, Weight: share})
				}
			}
		}
	}
	return out
}

// expandPaths resolves the services of path rules like a route's own. One with
// nothing running answers 503: its requests are not the app's.
func expandPaths(h *plan.HTTPRules, services map[string]plan.Service, running map[string]bool, weights map[string]map[string]int) *plan.HTTPRules {
	if h == nil || len(h.Paths) == 0 {
		return h
	}
	c := *h
	c.Paths = slices.Clone(h.Paths)
	for i, p := range c.Paths {
		if p.Service == "" {
			continue
		}
		up := expandUpstreams(plan.Route{Upstreams: []plan.Upstream{{Service: p.Service, Port: p.Port, Weight: 1}}}, services, running, weights)
		if len(up) == 0 {
			p = plan.PathRule{Path: p.Path, Status: 503}
		}
		p.Upstreams = up
		c.Paths[i] = p
	}
	return &c
}
