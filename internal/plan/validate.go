package plan

import (
	"errors"
	"fmt"
	"regexp"
)

var (
	hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	restarts  = map[string]bool{"": true, "no": true, "unless-stopped": true, "always": true, "on-failure": true}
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
		case c.EnvFile != "" && !c.System:
			return fmt.Errorf("service %q: env_file is allowed only for system components", c.Service)
		}
		services[c.Service] = true
	}
	routed := map[string]bool{}
	for _, r := range p.Routes {
		for _, u := range r.Upstreams {
			routed[u.Service] = true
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
