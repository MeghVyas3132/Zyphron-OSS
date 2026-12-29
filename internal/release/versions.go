package release

import (
	"fmt"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// LabelRelease marks a version container; the plan reconciler leaves these to
// the release machine.
const LabelRelease = runtime.LabelRelease

// LabelCommand marks a release command's container: <service id>/<release id>.
const LabelCommand = "zyphron.release-command"

// VersionContainers returns the replicas of one version, named
// <project>-<service>-<release>-<n>. Each is reachable only by its own name, so
// two versions never share a DNS name and Caddy can weight them separately.
func VersionContainers(s plan.Service, v plan.Version) []plan.Container {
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

// VersionLabels are the labels of every container of version v.
func VersionLabels(s plan.Service, v plan.Version) map[string]string {
	return map[string]string{runtime.LabelManaged: "true", runtime.LabelService: s.ID(), LabelRelease: v.ReleaseID}
}

// Upstreams are the dial addresses (as Caddy logs them) of a version's replicas.
func Upstreams(s plan.Service, releaseID string) []string {
	out := make([]string, 0, s.ReplicaCount())
	for n := 1; n <= s.ReplicaCount(); n++ {
		out = append(out, fmt.Sprintf("%s-%s-%d:%d", s.ID(), releaseID, n, s.Port))
	}
	return out
}
