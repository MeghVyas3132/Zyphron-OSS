package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"go.yaml.in/yaml/v3"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// DefaultSystemPath is the agent's bootstrap component file.
const DefaultSystemPath = "/etc/zyphron/system.yaml"

// LoadSystem reads the bootstrap components (Postgres, Caddy, ...) the agent runs
// even before the server exists. A missing file means none. Keys are the plan's
// JSON names; unknown keys are errors.
func LoadSystem(path string) (plan.Plan, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return plan.Plan{}, nil
	}
	if err != nil {
		return plan.Plan{}, err
	}
	var generic any
	if err := yaml.Unmarshal(b, &generic); err != nil {
		return plan.Plan{}, fmt.Errorf("%s: %w", path, err)
	}
	js, err := json.Marshal(generic)
	if err != nil {
		return plan.Plan{}, fmt.Errorf("%s: %w", path, err)
	}
	var p plan.Plan
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return plan.Plan{}, fmt.Errorf("%s: %w", path, err)
	}
	for i := range p.Containers {
		p.Containers[i].System = true
	}
	if err := p.Validate(); err != nil {
		return plan.Plan{}, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// MergeSystem returns the plan the agent enforces: the system components plus
// the server plan's containers, networks and routes. A server container that
// reuses a system service name is dropped and reported under that name.
func MergeSystem(system, server plan.Plan) (plan.Plan, map[string]error) {
	out := plan.Plan{Revision: server.Revision, Routes: server.Routes}
	errs := map[string]error{}
	taken := map[string]bool{}
	for _, c := range system.Containers {
		c.System = true
		out.Containers = append(out.Containers, c)
		taken[c.Service] = true
	}
	for _, c := range server.Containers {
		if taken[c.Service] {
			errs[c.Service] = fmt.Errorf("service %q is a system component; the server plan cannot replace it", c.Service)
			continue
		}
		c.System = false
		out.Containers = append(out.Containers, c)
	}
	seen := map[string]bool{}
	for _, n := range append(append([]string{}, system.Networks...), server.Networks...) {
		if !seen[n] {
			seen[n] = true
			out.Networks = append(out.Networks, n)
		}
	}
	return out, errs
}
