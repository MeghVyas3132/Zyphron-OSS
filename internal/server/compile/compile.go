// Package compile turns the server's model (projects, services, releases) into
// the plan the agent applies. It is pure: the database builds a Snapshot.
package compile

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// Errors of the model, shared by the store and the API.
var (
	ErrExists   = errors.New("already exists")
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid")
)

// Base is install-wide configuration.
type Base struct {
	Domain          string     // base domain, e.g. zyphron.art; "" uses sslip.io names under PublicIP
	PublicIP        netip.Addr // the server's public address (quick start without a domain)
	Network         string     // network every app container joins
	DefaultMemoryMB int        // memory limit for services that set none
}

// Host is label one level under the base domain, or, without one, under the
// server's IP on sslip.io (shop.203-0-113-7.sslip.io), which resolves without
// any DNS set up.
func (b Base) Host(label string) string {
	if b.Domain != "" || !b.PublicIP.IsValid() {
		return label + "." + b.Domain
	}
	ip := b.PublicIP.Unmap().String()
	return label + "." + strings.NewReplacer(".", "-", ":", "-").Replace(ip) + ".sslip.io"
}

// Snapshot is the model at one moment.
type Snapshot struct {
	Projects []Project
}

// Project groups services; its name is the first label of its hostnames.
type Project struct {
	Name       string
	Cloudflare bool      // behind Cloudflare's proxy (zyphron projects cloudflare)
	Services   []Service // in creation order: the first routed one gets the bare project name
}

// Service is a deployable app with its releases.
type Service struct {
	Name           string
	Port           int // 0: a worker, no route
	Replicas       int
	Strategy       string
	Policy         *plan.ReleasePolicy // nil: the spec defaults
	Env            map[string]string
	MemoryMB       int     // 0: the stack's default
	CPUs           float64 // 0: the stack's default
	MaxMemoryMB    int     // the OOM rule raises memory up to this; 0: MaxMemory's default
	Stack          string  // the framework its build detected ("" for a Dockerfile)
	HealthPath     string
	Domains        []string // custom domains that are routed (verified, or failing in their grace)
	ReleaseCommand []string // runs before the candidate takes traffic
	RequireTests   bool     // pipelines deploy only with passing tests
	PreviewPR      int      // a pull request's preview: its number (0: not a preview)
	PreviewOf      string   // a preview's production service
	Stable         *Release // last promoted release
	Candidate      *Release // release in progress
	Action         string
	ActionRevision int64
}

// Release is one built image of a service.
type Release struct {
	ID       string
	Image    string
	Strategy string // this deploy's strategy; "" uses the service's
}

// ReleaseRecord is a release as the API lists it.
type ReleaseRecord struct {
	ID         string          `json:"id"`
	Image      string          `json:"image"`
	Strategy   string          `json:"strategy,omitempty"`
	Status     string          `json:"status"`
	CreatedAt  time.Time       `json:"created_at"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
	Summary    json.RawMessage `json:"summary,omitempty"`
}

// StoredEvent is an agent event with the server's cursor.
type StoredEvent struct {
	Seq int64 `json:"seq"`
	release.Event
}

// Compile builds the agent's plan.
func Compile(snap Snapshot, base Base) plan.Plan {
	p := plan.Plan{Networks: []string{base.Network}}
	for _, proj := range snap.Projects {
		bareTaken := false
		for _, s := range proj.Services {
			if s.Stable == nil && s.Candidate == nil {
				continue // nothing built yet
			}
			if s.PreviewPR != 0 {
				s.ReleaseCommand = nil // a preview never runs migrations
			}
			ps := plan.Service{Project: proj.Name, Name: s.Name, Port: s.Port, Replicas: s.Replicas, HealthPath: s.HealthPath,
				Strategy: s.Strategy, Action: s.Action, ActionRevision: s.ActionRevision}
			pol := plan.DefaultReleasePolicy()
			if s.Policy != nil {
				pol = *s.Policy
			}
			ps.Release = &pol
			if s.Stable != nil {
				ps.Stable = version(s, *s.Stable, base, nil)
			}
			if s.Candidate != nil {
				ps.Candidate = version(s, *s.Candidate, base, s.ReleaseCommand)
				if s.Candidate.Strategy != "" {
					ps.Strategy = s.Candidate.Strategy
				}
			}
			p.Services = append(p.Services, ps)
			if s.Port == 0 {
				continue
			}
			var hosts []string
			if s.PreviewPR != 0 {
				hosts = []string{PreviewHost(proj, Service{Name: s.PreviewOf}, s.PreviewPR, base)}
			} else {
				label := s.Name + "-" + proj.Name
				if !bareTaken {
					label, bareTaken = proj.Name, true
				}
				hosts = append([]string{base.Host(label)}, s.Domains...)
			}
			p.Routes = append(p.Routes, plan.Route{Hosts: hosts, HealthPath: s.HealthPath, Cloudflare: proj.Cloudflare,
				Upstreams: []plan.Upstream{{Service: ps.ID(), Port: s.Port, Weight: 1}}})
		}
	}
	return p
}

func version(s Service, r Release, base Base, cmd []string) *plan.Version {
	return &plan.Version{ReleaseID: r.ID, ReleaseCommand: cmd, Container: plan.Container{
		Image: r.Image, Env: maps.Clone(s.Env), Networks: []string{base.Network},
		MemoryMB: memory(s, base), CPUs: cpus(s), Restart: "unless-stopped",
	}}
}

type limits struct {
	memoryMB int
	cpus     float64
}

// stackLimits are the limits of a service that sets none, by the framework its
// build detected (internal/build). Others get the server's default memory and
// one CPU.
var stackLimits = func() map[string]limits {
	m := map[string]limits{"go": {256, 0.5}, "static": {256, 0.5}}
	for _, js := range []string{"node", "bun", "express", "fastify", "nestjs", "nextjs", "nuxt", "sveltekit"} {
		m[js] = limits{512, 0.5}
	}
	for _, py := range []string{"django", "fastapi", "flask"} {
		m[py] = limits{512, 0.5}
	}
	return m
}()

func memory(s Service, base Base) int {
	if s.MemoryMB > 0 {
		return s.MemoryMB
	}
	if l, ok := stackLimits[s.Stack]; ok {
		return l.memoryMB
	}
	return base.DefaultMemoryMB
}

func cpus(s Service) float64 {
	if s.CPUs > 0 {
		return s.CPUs
	}
	if l, ok := stackLimits[s.Stack]; ok {
		return l.cpus
	}
	return 1
}

// Memory is the memory limit a service's containers get.
func Memory(s Service, base Base) int { return memory(s, base) }

// MaxMemory is how far the OOM rule may raise s: its own max, or 4x its
// limit, capped at allocatableMB (0: no cap).
func MaxMemory(s Service, base Base, allocatableMB int) int {
	if s.MaxMemoryMB > 0 {
		return s.MaxMemoryMB
	}
	m := 4 * memory(s, base)
	if allocatableMB > 0 {
		m = min(m, allocatableMB)
	}
	return m
}

// footprint is the memory a service holds now: each running version's replicas.
func footprint(s Service, base Base) int {
	versions := 0
	if s.Stable != nil {
		versions++
	}
	if s.Candidate != nil {
		versions++
	}
	return versions * max(s.Replicas, 1) * memory(s, base)
}

// Admit refuses a deploy of next (a new or changed service in project) when the
// memory limits of everything running, plus next's new version, would exceed
// allocatableMB (spec §7.12). The service's running version counts too: during a
// release both run.
func Admit(snap Snapshot, project string, next Service, allocatableMB int, base Base) error {
	need := max(next.Replicas, 1) * memory(next, base)
	for _, proj := range snap.Projects {
		for _, s := range proj.Services {
			if proj.Name == project && s.Name == next.Name {
				// Its new version replaces a candidate in progress, not the stable.
				s.Candidate = nil
			}
			need += footprint(s, base)
		}
	}
	if need > allocatableMB {
		return fmt.Errorf("not enough memory: this deploy needs %d MB of limits in all (running services plus the new version), the server can allocate %d MB; lower a memory limit or free memory", need, allocatableMB)
	}
	return nil
}

// Fits refuses a change to running services (replicas, memory) when the memory
// limits of everything running would exceed allocatableMB.
func Fits(snap Snapshot, allocatableMB int, base Base) error {
	need := 0
	for _, proj := range snap.Projects {
		for _, s := range proj.Services {
			need += footprint(s, base)
		}
	}
	if need > allocatableMB {
		return fmt.Errorf("not enough memory: running services would need %d MB of limits, the server can allocate %d MB; lower replicas or a memory limit, or free memory", need, allocatableMB)
	}
	return nil
}

// PreviewLimit is how many previews a project keeps; a newer one evicts the oldest.
const PreviewLimit = 3

var reservedRe = regexp.MustCompile(`^pr[0-9]+-`)

// Reserved reports whether name is kept for previews (pr<n>-...).
func Reserved(name string) bool { return reservedRe.MatchString(name) }

// PreviewName is the service name of service's preview for pull request pr.
func PreviewName(service string, pr int) string { return fmt.Sprintf("pr%d-%s", pr, service) }

// barer is the project's service that has the bare project name: the first
// routed, deployed production service.
func barer(proj Project) string {
	for _, s := range proj.Services {
		if s.PreviewPR == 0 && s.Port != 0 && (s.Stable != nil || s.Candidate != nil) {
			return s.Name
		}
	}
	return ""
}

// PreviewHost is the hostname of of's preview for pull request pr, one label
// under the base domain: pr-<n>-<project> for the service with the bare
// project name, pr-<n>-<service>-<project> for the others.
func PreviewHost(proj Project, of Service, pr int, base Base) string {
	if b := barer(proj); b == "" || b == of.Name {
		return base.Host(fmt.Sprintf("pr-%d-%s", pr, proj.Name))
	}
	return base.Host(fmt.Sprintf("pr-%d-%s-%s", pr, of.Name, proj.Name))
}

// PreviewsToEvict returns the project's oldest previews beyond limit.
func PreviewsToEvict(proj Project, limit int) []string {
	var previews []string
	for _, s := range proj.Services { // creation order: oldest first
		if s.PreviewPR != 0 {
			previews = append(previews, s.Name)
		}
	}
	if len(previews) <= limit {
		return nil
	}
	return previews[:len(previews)-limit]
}
