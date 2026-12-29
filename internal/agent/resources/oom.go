// Package resources holds the agent's resource rules (spec §7.12): a service
// OOM-killed again and again gets more memory while the host has room for it,
// and an incident otherwise.
package resources

import (
	"fmt"
	"sync"
	"time"
)

// OOMRule counts OOM kills per service and decides what to do about them.
type OOMRule struct {
	Window    time.Duration // kills counted over this window (30 min)
	Threshold int           // this many kills in the window trigger a decision (3)
	Cooldown  time.Duration // at most one raise per service per cooldown (1 h)

	mu     sync.Mutex
	kills  map[string][]time.Time
	raised map[string]time.Time
}

// NewOOMRule returns the rule with the spec's numbers.
func NewOOMRule() *OOMRule {
	return &OOMRule{Window: 30 * time.Minute, Threshold: 3, Cooldown: time.Hour}
}

// Decision is what to do about a service's OOM kills.
type Decision struct {
	Raise    int    // the new memory limit in MB; 0: none
	Incident bool   // open an incident instead
	Seen     string // what was observed, e.g. "OOM-killed 3 times in 30m0s at 256 MB"
	Why      string // Seen plus what was decided and why
}

// Observe records an OOM kill of service at.
func (r *OOMRule) Observe(service string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kills == nil {
		r.kills = map[string][]time.Time{}
	}
	r.kills[service] = append(r.kills[service], at)
}

// Decide looks at service's kills in the window ending now. With Threshold of
// them it raises the limit by half (to a multiple of 64 MB, at most maxMB)
// when the host has headroomMB free for it and the service was not raised
// within the cooldown; otherwise it opens an incident. The kills it decides
// on are spent.
func (r *OOMRule) Decide(service string, now time.Time, curMB, maxMB, headroomMB int) Decision {
	r.mu.Lock()
	defer r.mu.Unlock()
	var recent []time.Time
	for _, at := range r.kills[service] {
		if now.Sub(at) < r.Window && !at.After(now) {
			recent = append(recent, at)
		}
	}
	r.kills[service] = recent
	if len(recent) < r.Threshold {
		return Decision{}
	}
	delete(r.kills, service)
	seen := fmt.Sprintf("OOM-killed %d times in %s at %d MB", len(recent), r.Window, curMB)
	if last, ok := r.raised[service]; ok && now.Sub(last) < r.Cooldown {
		return Decision{Incident: true, Seen: seen, Why: fmt.Sprintf("%s, and already raised %s ago: not raising again within %s",
			seen, now.Sub(last).Round(time.Minute), r.Cooldown)}
	}
	if curMB >= maxMB {
		return Decision{Incident: true, Seen: seen, Why: fmt.Sprintf("%s, already at its max of %d MB", seen, maxMB)}
	}
	next := min((curMB*3/2+63)/64*64, maxMB)
	if next-curMB > headroomMB {
		return Decision{Incident: true, Seen: seen, Why: fmt.Sprintf("%s; raising to %d MB needs %d MB, the host has %d MB of headroom",
			seen, next, next-curMB, headroomMB)}
	}
	return Decision{Raise: next, Seen: seen, Why: seen}
}

// Raised records that service got the raise decided on: the cooldown begins.
func (r *OOMRule) Raised(service string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.raised == nil {
		r.raised = map[string]time.Time{}
	}
	r.raised[service] = at
}
