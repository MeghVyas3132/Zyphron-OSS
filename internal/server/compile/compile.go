// Package compile turns the server's model (projects, services, releases) into
// the plan the agent applies. It is pure: the database builds a Snapshot.
package compile

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	Domain          string // base domain, e.g. zyphron.art
	Network         string // network every app container joins
	DefaultMemoryMB int    // memory limit for services that set none
}

// Snapshot is the model at one moment.
type Snapshot struct {
	Projects []Project
}

// Project groups services; its name is the first label of its hostnames.
type Project struct {
	Name     string
	Services []Service // in creation order: the first routed one gets the bare project name
}

// Service is a deployable app with its releases.
type Service struct {
	Name           string
	Port           int // 0: a worker, no route
	Replicas       int
	Strategy       string
	Policy         *plan.ReleasePolicy // nil: the spec defaults
	Env            map[string]string
	MemoryMB       int
	CPUs           float64
	HealthPath     string
	Hosts          []string // custom domains
	ReleaseCommand []string // runs before the candidate takes traffic
	RequireTests   bool     // pipelines deploy only with passing tests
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
			label := s.Name + "-" + proj.Name
			if !bareTaken {
				label, bareTaken = proj.Name, true
			}
			hosts := append([]string{label + "." + base.Domain}, s.Hosts...)
			p.Routes = append(p.Routes, plan.Route{Hosts: hosts, HealthPath: s.HealthPath,
				Upstreams: []plan.Upstream{{Service: ps.ID(), Port: s.Port, Weight: 1}}})
		}
	}
	return p
}

func version(s Service, r Release, base Base, cmd []string) *plan.Version {
	return &plan.Version{ReleaseID: r.ID, ReleaseCommand: cmd, Container: plan.Container{
		Image: r.Image, Env: maps.Clone(s.Env), Networks: []string{base.Network},
		MemoryMB: memory(s, base), CPUs: s.CPUs, Restart: "unless-stopped",
	}}
}

func memory(s Service, base Base) int {
	if s.MemoryMB > 0 {
		return s.MemoryMB
	}
	return base.DefaultMemoryMB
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
