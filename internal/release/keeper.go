package release

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Keeper guards releases of Zyphron's own server (plan.Service.SelfDeploy).
// Before the switch, the new server's health path (a database ping) and
// /v1/whoami with the agent's token must answer 200 on its own address; after
// the switch, the agent's long-poll, which now goes through the new server,
// must succeed. Each within Timeout, of the new container's creation and of the
// switch, or the release ends on the previous server, whose containers stay
// warm until then; the failed ones are stopped and kept for inspection.
type Keeper struct {
	Timeout time.Duration // default 60 s; several of the agent's polls must fit in it
	// Whoami GETs /v1/whoami with the agent's token on upstream (host:port)
	// and returns the status code.
	Whoami func(ctx context.Context, upstream string) (int, error)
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

// keeperLate reports whether the time to get ready, counted from the new
// server's container, is spent. The agent's own absence does not count.
func (p *pass) keeperLate() bool {
	if p.st.KeeperSince.IsZero() {
		p.st.KeeperSince = p.now
	}
	return p.now.Sub(p.m.dataSince(p.st.KeeperSince)) > p.m.Keeper.timeout()
}

func (p *pass) container1() string { return fmt.Sprintf("%s-%s-1", p.s.ID(), p.st.Release) }

func (p *pass) upstream1() string { return fmt.Sprintf("%s:%d", p.container1(), p.s.Port) }

// serverWhoami is what the new server's /v1/whoami answers the agent's token.
func (p *pass) serverWhoami() string {
	if p.m.Keeper.Whoami == nil {
		return "unknown: the agent has no token to ask with"
	}
	ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
	defer cancel()
	code, err := p.m.Keeper.Whoami(ctx, p.upstream1())
	if err != nil {
		return err.Error()
	}
	return fmt.Sprint(code)
}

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
	upstream := p.upstream1()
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
	if !p.keeping() {
		return false, nil
	}
	if _, ok := p.have[p.container1()]; !ok || !p.keeperLate() { // without one its image is still pulled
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
	late := p.keeperLate() // starts the budget if the server was ready at once
	got := p.serverHealth()
	if got == "200" {
		who := p.serverWhoami()
		if who == "200" {
			return false, nil
		}
		if late {
			return true, p.fail(fmt.Sprintf("keeper: the new server %s's /v1/whoami answered %s to the agent's token for %s (want 200: is it on the right database?); the previous server keeps serving",
				p.st.Release, who, p.m.Keeper.timeout()))
		}
		return true, p.keepBoth()
	}
	if late {
		return true, p.fail(fmt.Sprintf("keeper: the new server %s's %s answered %s for %s (want 200: it pings the database); the previous server keeps serving",
			p.st.Release, p.healthPath(), got, p.m.Keeper.timeout()))
	}
	return true, p.keepBoth()
}

// keeperAfterSwitch switches back when the agent's long-poll has not got
// through the new server within the timeout of the switch.
func (p *pass) keeperAfterSwitch() (hold bool, err error) {
	st := p.st
	if !p.keeping() || st.KeeperPolled {
		return false, nil
	}
	if p.m.Keeper.PolledBy != nil && p.m.Keeper.PolledBy(st.Release, st.PhaseSince) {
		st.KeeperPolled = true
		return false, nil
	}
	if p.now.Sub(p.m.dataSince(st.PhaseSince)) > p.m.Keeper.timeout() {
		return true, p.rollback(PhaseRolledBack, fmt.Sprintf("keeper: the agent's long-poll through the new server %s has not succeeded for %s; switched back to %s",
			st.Release, p.m.Keeper.timeout(), st.Stable), nil)
	}
	return true, p.keepWatching()
}
