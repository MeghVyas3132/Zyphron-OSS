// Package watchdog notices when the agent or the outside-in watcher stops
// reporting to the server, and when it comes back.
package watchdog

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// Feed kinds; each has a ".resolved" counterpart. Both are incidents (emailed).
const (
	KindAgentSilent = "incident.agent_silent"
	KindWatchSilent = "incident.watch_silent"
)

// Store says when the agent and the watcher last reported.
type Store interface {
	AgentLastSeen(ctx context.Context) (at time.Time, ever bool, err error)
	WatchLastSeen(ctx context.Context) (at time.Time, ever bool, err error)
}

// Watchdog opens an incident when the agent has not reported for AgentAfter
// (3 min) or the watcher, once it has ever reported, for WatchAfter (5 min).
type Watchdog struct {
	Store      Store
	Feed       func(ctx context.Context, evs []release.Event) error
	Now        func() time.Time
	AgentAfter time.Duration
	WatchAfter time.Duration
	Log        *slog.Logger
	// Open returns the kinds reported and not resolved before this start, so
	// they are neither reported twice nor left open. Nil: none.
	Open func(ctx context.Context) ([]string, error)

	open map[string]bool
	// since: when it began to look, and again after the database was away. Who
	// could not report before gets the full time from then on.
	since time.Time
}

// Tick checks both once.
func (w *Watchdog) Tick(ctx context.Context) error {
	now := time.Now()
	if w.Now != nil {
		now = w.Now()
	}
	if w.open == nil {
		open := map[string]bool{}
		if w.Open != nil {
			kinds, err := w.Open(ctx)
			if err != nil {
				w.since = time.Time{}
				return err
			}
			for _, k := range kinds {
				open[k] = true
			}
		}
		w.open = open
	}
	if w.since.IsZero() {
		w.since = now
	}
	for _, c := range []struct {
		kind, who string
		after     time.Duration
		seen      func(context.Context) (time.Time, bool, error)
	}{
		{KindAgentSilent, "the agent", or(w.AgentAfter, 3*time.Minute), w.Store.AgentLastSeen},
		{KindWatchSilent, "the outside-in watcher", or(w.WatchAfter, 5*time.Minute), w.Store.WatchLastSeen},
	} {
		at, ever, err := c.seen(ctx)
		if err != nil {
			w.since = time.Time{}
			return err
		}
		if !ever {
			continue
		}
		quiet := now.Sub(at)
		var e release.Event
		switch {
		case quiet >= c.after && now.Sub(w.since) >= c.after && !w.open[c.kind]:
			e = event(c.kind, now, fmt.Sprintf("%s has not reported for %s (last at %s)", c.who,
				quiet.Round(time.Second), at.UTC().Format(time.RFC3339)))
		case quiet < c.after && w.open[c.kind]:
			e = event(c.kind+".resolved", now, c.who+" is reporting again")
		default:
			continue
		}
		if w.Feed != nil {
			if err := w.Feed(ctx, []release.Event{e}); err != nil {
				return err // and again at the next tick
			}
		}
		w.open[c.kind] = e.Kind == c.kind
	}
	return nil
}

// Run ticks every 30 seconds until ctx ends.
func (w *Watchdog) Run(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := w.Tick(ctx); err != nil && w.Log != nil && ctx.Err() == nil {
				w.Log.Error("watchdog", "err", err)
			}
		}
	}
}

func event(kind string, at time.Time, msg string) release.Event {
	return release.Event{ID: fmt.Sprintf("%s-%d", kind, at.UnixNano()), Service: "zyphron", Kind: kind, Message: msg, At: at.UTC()}
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
