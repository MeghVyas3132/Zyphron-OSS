package release

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Keeper guards releases of Zyphron's own server (plan.Service.SelfDeploy).
// Before the switch, the new server's health path (a database ping) must
// answer 200 on its own address; after the switch, the agent's long-poll,
// which now goes through the new server, must succeed. Either failing within
// Timeout ends the release on the previous server, whose containers stay warm
// until then; the failed ones are stopped and kept for inspection.
type Keeper struct {
	Timeout time.Duration // default 60 s
	// PolledBy reports whether a long-poll the agent began after since was
	// answered by the server of release (servers stamp their release on answers).
	PolledBy func(release string, since time.Time) bool
}

func (k *Keeper) timeout() time.Duration {
	if k.Timeout > 0 {
		return k.Timeout
	}
	return time.Minute
}

func (p *pass) keeping() bool { return p.s.SelfDeploy && p.m.Keeper != nil }

func (p *pass) healthPath() string {
	if p.s.HealthPath != "" {
		return p.s.HealthPath
	}
	return "/healthz"
}

// serverHealth is what the new server's health path answers on replica 1 ("200",
// "503", or the error).
func (p *pass) serverHealth() string {
	if p.m.Probe == nil {
		return "unknown: the agent has no readiness probe (--caddy-probe), so the keeper cannot check the new server"
	}
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	upstream := fmt.Sprintf("%s-%s-1:%d", p.s.ID(), p.st.Release, p.s.Port)
	if bp, ok := p.m.Probe.(BodyProber); ok {
		code, body, err := bp.ProbeBody(ctx, upstream, p.healthPath())
		if err != nil {
			return err.Error()
		}
		if body = strings.TrimSpace(body); body != "" && code != 200 {
			if len(body) > 300 {
				body = body[:300] + "..."
			}
			return fmt.Sprintf("%d %s", code, body)
		}
		return fmt.Sprint(code)
	}
	code, err := p.m.Probe.Probe(ctx, upstream, p.healthPath())
	if err != nil {
		return err.Error()
	}
	return fmt.Sprint(code)
}

// keeperStarting fails a new server that is not ready within the keeper's
// timeout (shorter than a normal release's), naming what its health path said.
func (p *pass) keeperStarting() (bool, error) {
	if !p.keeping() || p.now.Sub(p.st.PhaseSince) <= p.m.Keeper.timeout() {
		return false, nil
	}
	return true, p.fail(fmt.Sprintf("keeper: the new server %s was not ready within %s; %s answered %s; the previous server keeps serving",
		p.st.Release, p.m.Keeper.timeout(), p.healthPath(), p.serverHealth()))
}

// keeperBeforeSwitch holds the switch until the new server's health path
// answers 200, and fails the release after the timeout.
func (p *pass) keeperBeforeSwitch() (hold bool, err error) {
	if !p.keeping() {
		return false, nil
	}
	got := p.serverHealth()
	if got == "200" {
		return false, nil
	}
	if p.now.Sub(p.st.PhaseSince) > p.m.Keeper.timeout() {
		return true, p.fail(fmt.Sprintf("keeper: the new server %s's %s answered %s for %s (want 200: it pings the database); the previous server keeps serving",
			p.st.Release, p.healthPath(), got, p.m.Keeper.timeout()))
	}
	return true, p.keepBoth()
}

// keeperAfterSwitch switches back when the agent's long-poll has not got
// through the new server within the timeout.
func (p *pass) keeperAfterSwitch() (hold bool, err error) {
	st := p.st
	if !p.keeping() || st.KeeperPolled {
		return false, nil
	}
	if p.m.Keeper.PolledBy != nil && p.m.Keeper.PolledBy(st.Release, st.PhaseSince) {
		st.KeeperPolled = true
		return false, nil
	}
	if p.now.Sub(st.PhaseSince) > p.m.Keeper.timeout() {
		return true, p.rollback(PhaseRolledBack, fmt.Sprintf("keeper: the agent's long-poll through the new server %s has not succeeded for %s; switched back to %s",
			st.Release, p.m.Keeper.timeout(), st.Stable), nil)
	}
	return true, p.keepWatching()
}
