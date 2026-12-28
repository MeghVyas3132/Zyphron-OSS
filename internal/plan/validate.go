package plan

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

var (
	hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// dockerName is what Docker accepts as a container or volume name.
	dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	restarts   = map[string]bool{"": true, "no": true, "unless-stopped": true, "always": true, "on-failure": true}
)

// Validate reports the first problem that would make the plan unsafe to apply.
func (p Plan) Validate() error {
	if p.Revision < 0 {
		return errors.New("revision must not be negative")
	}
	services := make(map[string]bool, len(p.Containers))
	for i, c := range p.Containers {
		switch {
		case c.Service == "":
			return fmt.Errorf("container %d: service is required", i)
		case !dockerName.MatchString(c.Service):
			return fmt.Errorf("container %d: service %q has characters Docker does not allow", i, c.Service)
		case c.Name != "" && !dockerName.MatchString(c.Name):
			return fmt.Errorf("service %q: container name %q has characters Docker does not allow", c.Service, c.Name)
		case services[c.Service]:
			return fmt.Errorf("duplicate service %q", c.Service)
		case c.Image == "":
			return fmt.Errorf("service %q: image is required", c.Service)
		case !restarts[c.Restart]:
			return fmt.Errorf("service %q: unknown restart policy %q", c.Service, c.Restart)
		case c.Update != "" && c.Update != UpdateRecreate:
			return fmt.Errorf("service %q: unknown update mode %q", c.Service, c.Update)
		case c.MemoryMB < 0 || c.CPUs < 0:
			return fmt.Errorf("service %q: limits must not be negative", c.Service)
		case len(c.SecurityOpt) > 0 && !c.System:
			return fmt.Errorf("service %q: security_opt is allowed only in system.yaml", c.Service)
		case len(c.Sysctls) > 0 && !c.System:
			return fmt.Errorf("service %q: sysctls are allowed only in system.yaml", c.Service)
		case c.EnvFile != "" && !c.System:
			return fmt.Errorf("service %q: env_file is allowed only for system components", c.Service)
		}
		for _, m := range c.Volumes {
			if err := validMount(m); err != nil {
				return fmt.Errorf("service %q: %w", c.Service, err)
			}
		}
		services[c.Service] = true
	}
	if p.Dashboard != nil {
		if err := validHost(p.Dashboard.Host); err != nil {
			return fmt.Errorf("dashboard: %w", err)
		}
	}
	for _, n := range p.ProjectNetworks {
		if !dockerName.MatchString(n) {
			return fmt.Errorf("bad project network %q", n)
		}
	}
	for _, a := range p.Adopted {
		switch {
		case !dockerName.MatchString(a.Name):
			return fmt.Errorf("adopted container %q: not a container name", a.Name)
		case services[a.Name]:
			return fmt.Errorf("adopted container %q: the name is taken", a.Name)
		case a.Project == "":
			return fmt.Errorf("adopted container %q: project is required", a.Name)
		case !restarts[a.Restart]:
			return fmt.Errorf("adopted container %q: unknown restart policy %q", a.Name, a.Restart)
		case a.MemoryMB < 0 || a.CPUs < 0:
			return fmt.Errorf("adopted container %q: limits must not be negative", a.Name)
		}
		for _, n := range a.Networks {
			if !dockerName.MatchString(n) {
				return fmt.Errorf("adopted container %q: bad network %q", a.Name, n)
			}
		}
		services[a.Name] = true // routes may name it
	}
	routed := map[string]bool{}
	for _, r := range p.Routes {
		for _, u := range r.Upstreams {
			routed[u.Service] = true
		}
		if r.HTTP != nil {
			for _, x := range r.HTTP.Paths {
				routed[x.Service] = true
			}
		}
	}
	for _, s := range p.Services {
		id := s.ID()
		if services[id] {
			return fmt.Errorf("duplicate service %q", id)
		}
		if err := validateService(s, routed[id]); err != nil {
			return err
		}
		services[id] = true
	}
	for i, r := range p.Routes {
		if len(r.Hosts) == 0 {
			return fmt.Errorf("route %d: at least one host is required", i)
		}
		for _, h := range r.Hosts {
			if err := validHost(h); err != nil {
				return fmt.Errorf("route %d: %w", i, err)
			}
		}
		if err := r.HTTP.Validate(); err != nil {
			return fmt.Errorf("route %d: %w", i, err)
		}
		if r.HTTP != nil {
			for _, x := range r.HTTP.Paths {
				if x.Service != "" && !services[x.Service] {
					return fmt.Errorf("route %d: path %s goes to %q, which is no service or adopted container", i, x.Path, x.Service)
				}
			}
		}
		if len(r.Upstreams) == 0 {
			return fmt.Errorf("route %d: at least one upstream is required", i)
		}
		total := 0
		for _, u := range r.Upstreams {
			if !services[u.Service] {
				return fmt.Errorf("route %d: upstream names unknown service %q", i, u.Service)
			}
			if u.Weight < 0 {
				return fmt.Errorf("route %d: weight must not be negative", i)
			}
			if u.Port <= 0 || u.Port > 65535 {
				return fmt.Errorf("route %d: upstream %q port %d out of range", i, u.Service, u.Port)
			}
			total += u.Weight
		}
		if total == 0 {
			return fmt.Errorf("route %d: at least one upstream weight must be above zero", i)
		}
	}
	return nil
}

// validMount accepts a named volume or a clean absolute host path, mounted at
// a clean absolute path other than "/". Docker reads them as "source:target",
// so neither may hold a colon.
func validMount(m Mount) error {
	switch {
	case m.Target == "/" || !path.IsAbs(m.Target) || path.Clean(m.Target) != m.Target || strings.Contains(m.Target, ":"):
		return fmt.Errorf("volume target %q must be a clean absolute path other than /", m.Target)
	case strings.HasPrefix(m.Source, "/"):
		if path.Clean(m.Source) != m.Source || strings.Contains(m.Source, ":") {
			return fmt.Errorf("volume source %q must be a clean absolute path", m.Source)
		}
	case len(m.Source) < 2 || !dockerName.MatchString(m.Source):
		return fmt.Errorf("volume source %q must be a volume name or an absolute path", m.Source)
	}
	return nil
}

// validHost accepts lowercase DNS names and a single leading "*." wildcard.
func validHost(h string) error {
	name := h
	if len(name) > 2 && name[:2] == "*." {
		name = name[2:]
	}
	if len(name) == 0 || len(name) > 253 {
		return fmt.Errorf("invalid host %q", h)
	}
	start := 0
	for i := 0; i <= len(name); i++ {
		if i == len(name) || name[i] == '.' {
			if !hostLabel.MatchString(name[start:i]) {
				return fmt.Errorf("invalid host %q", h)
			}
			start = i + 1
		}
	}
	return nil
}
