package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cron"
)

// Release strategies (spec §7.4).
const (
	StrategyBlueGreen = "blue-green"
	StrategyCanary    = "canary"
	StrategyRolling   = "rolling"
	StrategyRecreate  = "recreate"
)

// Manual release actions. Each applies once per ActionRevision.
const (
	ActionPromote = "promote"
	ActionPause   = "pause"
	ActionResume  = "resume"
	ActionAbort   = "abort"
)

// Service is a deployable app whose versions the agent releases itself. Its
// containers are not listed in Plan.Containers: the agent derives them from the
// versions.
type Service struct {
	Project  string `json:"project"`
	Name     string `json:"name"`
	Port     int    `json:"port,omitempty"`     // container port Caddy routes to; 0 for workers
	Replicas int    `json:"replicas,omitempty"` // 0 means 1
	// HealthPath is probed before a version gets traffic (any non-5xx answer
	// passes); "" means "/".
	HealthPath string `json:"health_path,omitempty"`
	// Strategy is blue-green, canary, rolling or recreate; "" picks blue-green for
	// one replica and rolling for more.
	Strategy  string         `json:"strategy,omitempty"`
	Stable    *Version       `json:"stable,omitempty"`    // nil on the first deploy
	Candidate *Version       `json:"candidate,omitempty"` // nil when no release is in progress
	Release   *ReleasePolicy `json:"release,omitempty"`
	// Action is a manual control ("", promote, pause, resume, abort). The agent
	// applies it once per ActionRevision.
	Action         string `json:"action,omitempty"`
	ActionRevision int64  `json:"action_revision,omitempty"`
	// Cron jobs run in the stable version's image, env, networks and volumes.
	Cron []CronJob `json:"cron,omitempty"`
	// SelfDeploy marks Zyphron's own server (project zyphron, service server):
	// the agent checks a new version's health and its own long-poll through it
	// before keeping it, and switches back otherwise.
	SelfDeploy bool `json:"self_deploy,omitempty"`
	// NoHeal keeps the agent from restarting a copy that stops answering; it is
	// reported all the same.
	NoHeal bool `json:"no_heal,omitempty"`
}

// CronJob is a command a service runs on a schedule.
type CronJob struct {
	Name     string   `json:"name"`
	Schedule string   `json:"schedule"` // five-field cron, or @hourly, @daily, ...
	Command  []string `json:"command"`
	// Timezone is the IANA zone the schedule is read in ("" is UTC).
	Timezone   string `json:"timezone,omitempty"`
	TimeoutSec int    `json:"timeout,omitempty"` // 0: one hour
}

// ID is the service's identity in the plan and in routes: "<project>-<name>".
func (s Service) ID() string { return s.Project + "-" + s.Name }

// ReplicaCount is Replicas, with 0 meaning 1.
func (s Service) ReplicaCount() int { return max(s.Replicas, 1) }

// EffectiveStrategy resolves the default strategy.
func (s Service) EffectiveStrategy() string {
	if s.Strategy != "" {
		return s.Strategy
	}
	if s.ReplicaCount() > 1 {
		return StrategyRolling
	}
	return StrategyBlueGreen
}

// Version is one release of a service. Container is the template for each
// replica; the agent names and labels the containers.
type Version struct {
	ReleaseID      string    `json:"release_id"`
	Container      Container `json:"container"`
	ReleaseCommand []string  `json:"release_command,omitempty"` // one-off job before traffic shifts
}

// ReleasePolicy holds every threshold and timing of a release, so tests can use
// milliseconds.
type ReleasePolicy struct {
	CanarySteps    []int    `json:"canary_steps"`
	StepHold       Duration `json:"step_hold"`
	BlueGreenHold  Duration `json:"blue_green_hold"`
	Watch          Duration `json:"watch"`
	LowTrafficWait Duration `json:"low_traffic_wait"`
	ReadyTimeout   Duration `json:"ready_timeout"` // how long a candidate may take to pass readiness
	// CommandTimeout is how long the release command (migrations) may run;
	// 0 means the default, 10 minutes.
	CommandTimeout  Duration `json:"command_timeout,omitempty"`
	MinRequests     int      `json:"min_requests"`
	MinSamples      int      `json:"min_samples"`
	ReadyPasses     int      `json:"ready_passes"`
	MaxErrorRate    float64  `json:"max_error_rate"`
	ErrorRateFactor float64  `json:"error_rate_factor"`
	P95Factor       float64  `json:"p95_factor"`
	P95SlackMS      int      `json:"p95_slack_ms"`
	KeepReleases    int      `json:"keep_releases"`
}

// DefaultReleasePolicy returns the spec's defaults (§7.4).
func DefaultReleasePolicy() ReleasePolicy {
	return ReleasePolicy{
		CanarySteps:     []int{5, 25, 50, 100},
		StepHold:        Duration(2 * time.Minute),
		BlueGreenHold:   Duration(15 * time.Minute),
		Watch:           Duration(10 * time.Minute),
		LowTrafficWait:  Duration(10 * time.Minute),
		ReadyTimeout:    Duration(5 * time.Minute),
		CommandTimeout:  Duration(10 * time.Minute),
		MinRequests:     100,
		MinSamples:      50,
		ReadyPasses:     3,
		MaxErrorRate:    0.01,
		ErrorRateFactor: 2,
		P95Factor:       1.5,
		P95SlackMS:      100,
		KeepReleases:    5,
	}
}

// Duration is a time.Duration written in JSON as a Go duration string ("2m").
type Duration time.Duration

// D returns d as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// MarshalJSON writes d as a string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// UnmarshalJSON reads a non-negative duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"2m\": %s", b)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("duration %q must not be negative", s)
	}
	*d = Duration(v)
	return nil
}

var (
	strategies = map[string]bool{"": true, StrategyBlueGreen: true, StrategyCanary: true, StrategyRolling: true, StrategyRecreate: true}
	actions    = map[string]bool{"": true, ActionPromote: true, ActionPause: true, ActionResume: true, ActionAbort: true}
)

// validateService checks one service; routed says whether a route sends traffic to it.
func validateService(s Service, routed bool) error {
	id := s.ID()
	switch {
	case !hostLabel.MatchString(s.Project):
		return fmt.Errorf("service %q: project must be a lowercase DNS label", id)
	case !hostLabel.MatchString(s.Name):
		return fmt.Errorf("service %q: name must be a lowercase DNS label", id)
	case s.Port < 0 || s.Port > 65535:
		return fmt.Errorf("service %q: port %d out of range", id, s.Port)
	case s.Port == 0 && routed:
		return fmt.Errorf("service %q: a routed service needs a port", id)
	case s.Replicas < 0:
		return fmt.Errorf("service %q: replicas must not be negative", id)
	case !strategies[s.Strategy]:
		return fmt.Errorf("service %q: unknown strategy %q", id, s.Strategy)
	case s.Strategy == StrategyRecreate && routed:
		return fmt.Errorf("service %q: recreate would drop traffic on a routed service; use blue-green, canary or rolling", id)
	case !actions[s.Action]:
		return fmt.Errorf("service %q: unknown action %q", id, s.Action)
	case s.Candidate != nil && s.Release == nil:
		return fmt.Errorf("service %q: a candidate needs a release policy", id)
	}
	for _, v := range []*Version{s.Stable, s.Candidate} {
		if v == nil {
			continue
		}
		if !hostLabel.MatchString(v.ReleaseID) {
			return fmt.Errorf("service %q: release id %q must be a lowercase DNS label", id, v.ReleaseID)
		}
		if v.Container.Image == "" {
			return fmt.Errorf("service %q: release %s: image is required", id, v.ReleaseID)
		}
		for _, n := range v.Container.Networks {
			if !dockerName.MatchString(n) {
				return fmt.Errorf("service %q: release %s: bad network %q", id, v.ReleaseID, n)
			}
		}
		for _, m := range v.Container.Volumes {
			if err := validMount(m); err != nil {
				return fmt.Errorf("service %q: release %s: %w", id, v.ReleaseID, err)
			}
		}
	}
	names := map[string]bool{}
	for _, c := range s.Cron {
		if err := c.validate(); err != nil {
			return fmt.Errorf("service %q: cron %q: %w", id, c.Name, err)
		}
		if names[c.Name] {
			return fmt.Errorf("service %q: cron %q is listed twice", id, c.Name)
		}
		names[c.Name] = true
	}
	if s.Stable != nil && s.Candidate != nil && s.Stable.ReleaseID == s.Candidate.ReleaseID {
		return fmt.Errorf("service %q: stable and candidate are the same release %s", id, s.Stable.ReleaseID)
	}
	if s.Release != nil {
		if err := s.Release.validate(); err != nil {
			return fmt.Errorf("service %q: %w", id, err)
		}
	}
	return nil
}

func (p ReleasePolicy) validate() error {
	prev := 0
	for _, step := range p.CanarySteps {
		if step <= prev || step > 100 {
			return fmt.Errorf("canary steps must increase strictly within 1..100: %v", p.CanarySteps)
		}
		prev = step
	}
	if prev != 100 {
		return fmt.Errorf("canary steps must end at 100: %v", p.CanarySteps)
	}
	if p.MinRequests < 0 || p.MinSamples < 0 || p.ReadyPasses < 0 || p.P95SlackMS < 0 || p.KeepReleases < 0 {
		return errors.New("release counts must not be negative")
	}
	if p.MaxErrorRate < 0 || p.MaxErrorRate > 1 || p.ErrorRateFactor < 0 || p.P95Factor < 0 {
		return errors.New("release thresholds out of range")
	}
	return nil
}

func (c CronJob) validate() error {
	switch {
	case !hostLabel.MatchString(c.Name):
		return errors.New("name must be a lowercase DNS label")
	case len(c.Command) == 0:
		return errors.New("command is required")
	case c.TimeoutSec < 0:
		return errors.New("timeout must not be negative")
	}
	if _, err := cron.Parse(c.Schedule); err != nil {
		return err
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return fmt.Errorf("timezone: %w", err)
	}
	return nil
}
