package agent

import (
	"fmt"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// LabelRelease marks a version container of a plan service. Such containers
// belong to the release machine; the plan reconciler never touches them.
const LabelRelease = "art.zyphron.release"

// versionContainers returns the replicas of one version, named
// <project>-<service>-<release>-<n>. Each is reachable only by its own name, so
// two versions never share a DNS name and Caddy can weight them separately.
func versionContainers(s plan.Service, v plan.Version) []plan.Container {
	out := make([]plan.Container, 0, s.ReplicaCount())
	for n := 1; n <= s.ReplicaCount(); n++ {
		c := v.Container
		c.Service = s.ID()
		c.Name = fmt.Sprintf("%s-%s-%d", s.ID(), v.ReleaseID, n)
		c.Aliases = []string{c.Name}
		c.System = false
		out = append(out, c)
	}
	return out
}

// versionLabels are the labels of every container of version v.
func versionLabels(s plan.Service, v plan.Version) map[string]string {
	return map[string]string{LabelManaged: "true", LabelService: s.ID(), LabelRelease: v.ReleaseID}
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
		for _, v := range []*plan.Version{s.Stable, s.Candidate} {
			if v == nil {
				continue
			}
			w := weights[u.Service][v.ReleaseID]
			if w <= 0 {
				continue
			}
			var up []string
			for _, c := range versionContainers(s, *v) {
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
