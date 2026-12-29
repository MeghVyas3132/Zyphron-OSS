package domains

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// Domain statuses. A failing domain stays routed until its grace runs out;
// then it is pending again (unrouted) until DNS points back.
const (
	StatusPending  = "pending"
	StatusVerified = "verified"
	StatusFailing  = "failing"
)

// Feed kinds. Unrouted is emailed: a site stopped being served.
const (
	KindVerified = "domain.verified"
	KindFailing  = "domain.failing"
	KindUnrouted = "domain.unrouted"
)

// Routed reports whether a domain in status gets a route (and a certificate).
func Routed(status string) bool { return status == StatusVerified || status == StatusFailing }

// Domain is a custom hostname of a project.
type Domain struct {
	Host         string    `json:"host"`
	Project      string    `json:"project"`
	Label        string    `json:"-"`                 // the project's name under the base domain
	Service      string    `json:"service,omitempty"` // "" routes to the project's main service
	Status       string    `json:"status"`
	Why          string    `json:"why,omitempty"` // the last check's result
	Proxied      bool      `json:"proxied,omitempty"`
	CheckedAt    time.Time `json:"checked_at,omitzero"`
	FailingSince time.Time `json:"failing_since,omitzero"`
}

// Store is where domains and their status live.
type Store interface {
	Domains(ctx context.Context) ([]Domain, error)
	SetDomainStatus(ctx context.Context, host, status, why string, at time.Time) error
}

// Poller checks domains: pending ones on every call (the owner is waiting on
// DNS), routed ones every Recheck. A routed domain that fails for Grace is
// unrouted.
type Poller struct {
	Store    Store
	Verifier Verifier
	Grace    time.Duration // default 72h
	Recheck  time.Duration // default 6h
	Now      func() time.Time
	Feed     func(ctx context.Context, evs []release.Event)
	Publish  func(ctx context.Context) error // recompile the plan after routing changes
	Added    <-chan struct{}                 // a new domain, which is checked at once
	Log      *slog.Logger

	unpublished bool // routes changed and Publish has not succeeded since
}

// CheckAll checks every domain that is due and publishes once if any route
// changed, now or the last time when publishing failed.
func (p *Poller) CheckAll(ctx context.Context) error {
	now := p.now()
	ds, err := p.Store.Domains(ctx)
	if err != nil {
		return err
	}
	var errs []error
	var evs []release.Event
	for _, d := range ds {
		if d.Status != StatusPending && now.Sub(d.CheckedAt) < p.recheck() {
			continue
		}
		ok, why := p.Verifier.Check(ctx, d.Host, cmp.Or(d.Label, d.Project), d.Proxied)
		next, kind := p.next(d, ok, now)
		if err := p.Store.SetDomainStatus(ctx, d.Host, next, why, now); err != nil {
			errs = append(errs, err)
			continue
		}
		if Routed(next) != Routed(d.Status) {
			p.unpublished = true
		}
		if kind != "" {
			evs = append(evs, event(d, kind, why, now))
		}
	}
	if len(evs) > 0 && p.Feed != nil {
		p.Feed(ctx, evs)
	}
	if p.unpublished && p.Publish != nil {
		err := p.Publish(ctx)
		p.unpublished = err != nil
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// next is the status after a check, and the event to record (if any).
func (p *Poller) next(d Domain, ok bool, now time.Time) (string, string) {
	switch {
	case ok && d.Status != StatusVerified:
		return StatusVerified, KindVerified
	case ok:
		return StatusVerified, ""
	case d.Status == StatusVerified:
		return StatusFailing, KindFailing
	case d.Status == StatusFailing && now.Sub(d.FailingSince) >= p.grace():
		return StatusPending, KindUnrouted
	}
	return d.Status, ""
}

func event(d Domain, kind, why string, at time.Time) release.Event {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	msg := map[string]string{
		KindVerified: fmt.Sprintf("%s points at this server (%s): routed to %s", d.Host, why, d.Project),
		KindFailing:  fmt.Sprintf("%s no longer points at this server: %s. Still routed for now", d.Host, why),
		KindUnrouted: fmt.Sprintf("%s has not pointed at this server for a while (%s): no longer routed", d.Host, why),
	}[kind]
	return release.Event{ID: "domain-" + hex.EncodeToString(b), Service: d.Project, Kind: kind, Message: msg, At: at.UTC()}
}

// Run checks every minute until ctx ends.
func (p *Poller) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if err := p.CheckAll(ctx); err != nil && ctx.Err() == nil && p.Log != nil {
			p.Log.Error("domain checks", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.Added:
		}
	}
}

func (p *Poller) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Poller) grace() time.Duration {
	if p.Grace > 0 {
		return p.Grace
	}
	return 72 * time.Hour
}

func (p *Poller) recheck() time.Duration {
	if p.Recheck > 0 {
		return p.Recheck
	}
	return 6 * time.Hour
}
