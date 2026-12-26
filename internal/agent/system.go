package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// DefaultSystemPath is the agent's bootstrap component file.
const DefaultSystemPath = "/etc/zyphron/system.yaml"

// Install profiles: lite deploys images only (no BuildKit, no registry);
// full has everything.
const (
	ProfileLite = "lite"
	ProfileFull = "full"
)

// LoadSystem reads the full profile's bootstrap components.
func LoadSystem(path string) (plan.Plan, error) { return LoadSystemProfile(path, ProfileFull) }

// LoadSystemProfile reads the bootstrap components (Postgres, Caddy, ...) the
// agent runs even before the server exists. A missing file means none. Keys
// are the plan's JSON names; unknown keys are errors. A component with
// `profiles: [...]` runs only in those profiles; without it, in every profile.
func LoadSystemProfile(path, profile string) (plan.Plan, error) {
	if profile != ProfileLite && profile != ProfileFull {
		return plan.Plan{}, fmt.Errorf("profile %q: want %s or %s", profile, ProfileLite, ProfileFull)
	}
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
	if generic, err = byProfile(generic, profile); err != nil {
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
		p.Containers[i].Sysctls = knownSysctls(p.Containers[i].Sysctls, "/proc/sys")
	}
	if err := p.Validate(); err != nil {
		return plan.Plan{}, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// knownSysctls leaves out the settings this kernel does not have: a container
// that asks for one does not start.
func knownSysctls(want map[string]string, procSys string) map[string]string {
	var out map[string]string
	for k, v := range want {
		if _, err := os.Stat(filepath.Join(procSys, filepath.FromSlash(strings.ReplaceAll(k, ".", "/")))); err != nil {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[k] = v
	}
	return out
}

// byProfile drops the containers whose `profiles` leave profile out, and the
// `profiles` keys themselves (they are not plan fields).
func byProfile(doc any, profile string) (any, error) {
	m, ok := doc.(map[string]any)
	if !ok {
		return doc, nil
	}
	list, ok := m["containers"].([]any)
	if !ok {
		return doc, nil
	}
	kept := []any{}
	for _, item := range list {
		c, ok := item.(map[string]any)
		if !ok {
			kept = append(kept, item)
			continue
		}
		raw, has := c["profiles"]
		delete(c, "profiles")
		if !has {
			kept = append(kept, c)
			continue
		}
		names, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("%v: profiles must be a list", c["service"])
		}
		in := false
		for _, n := range names {
			if n != ProfileLite && n != ProfileFull {
				return nil, fmt.Errorf("%v: unknown profile %v", c["service"], n)
			}
			in = in || n == profile
		}
		if in {
			kept = append(kept, c)
		}
	}
	m["containers"] = kept
	return m, nil
}

// MergeSystem returns the plan the agent enforces: the system components plus
// the server plan's containers, networks and routes. A server container that
// reuses a system service name is dropped and reported under that name.
func MergeSystem(system, server plan.Plan) (plan.Plan, map[string]error) {
	out := plan.Plan{Revision: server.Revision, Routes: server.Routes, ProjectNetworks: server.ProjectNetworks}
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
