package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

// SLOStore reads what objectives are measured with (db.DB satisfies it).
type SLOStore interface {
	Snapshot(ctx context.Context) (compile.Snapshot, error)
	RequestCounts(ctx context.Context, now time.Time, window time.Duration) (map[string]ops.Counts, error)
	IncidentEvents(ctx context.Context, since time.Time) ([]compile.StoredEvent, error)
	OpenProblems(ctx context.Context) ([]compile.StoredEvent, error)
}

// SLOs measures every service that visitors reach, over the time before now, the
// least budget first. Previews promise nothing.
func SLOs(ctx context.Context, st SLOStore, window time.Duration, now time.Time) ([]ops.SLO, error) {
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := st.RequestCounts(ctx, now, window)
	if err != nil {
		return nil, err
	}
	evs, err := st.IncidentEvents(ctx, now.Add(-historyFor))
	if err != nil {
		return nil, err
	}
	incidents, out := ops.Incidents(evs), []ops.SLO{}
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			if s.Port == 0 || s.PreviewPR != 0 || s.Stable == nil {
				continue
			}
			target, own := ops.Target(s)
			id := p.Name + "-" + s.Name
			out = append(out, ops.Measure(id, target, own, counts[id].Window, incidents, window, s.CreatedAt, now))
		}
	}
	ops.SortSLOs(out)
	return out, nil
}

// WatchBurn looks once whether a service uses its error budget too fast, or no
// longer does. It keeps nothing: what is open is in the feed.
func WatchBurn(ctx context.Context, st SLOStore, feed func(context.Context, []release.Event), now time.Time) error {
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return err
	}
	counts, err := st.RequestCounts(ctx, now, 6*time.Hour)
	if err != nil {
		return err
	}
	open, err := st.OpenProblems(ctx)
	if err != nil {
		return err
	}
	var out []release.Event
	known := map[string]bool{}
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			if s.PreviewPR != 0 {
				continue
			}
			target, _ := ops.Target(s)
			id := p.Name + "-" + s.Name
			known[id] = true
			if e, ok := ops.Burn(id, target, counts[id], open, now); ok {
				out = append(out, e)
			}
		}
	}
	for _, e := range open { // the service is gone, and its problem with it
		if e.Kind == ops.KindBurn && !known[e.Service] {
			e, _ := ops.Burn(e.Service, ops.DefaultTarget, ops.Counts{}, open, now)
			out = append(out, e)
		}
	}
	if len(out) > 0 {
		feed(ctx, out)
	}
	return nil
}

// RunBurn watches every minute until ctx ends.
func RunBurn(ctx context.Context, st SLOStore, feed func(context.Context, []release.Event), log *slog.Logger) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := WatchBurn(ctx, st, feed, time.Now()); err != nil && ctx.Err() == nil {
				log.Error("error budgets", "err", err)
			}
		}
	}
}

func (s *server) slo(w http.ResponseWriter, r *http.Request) {
	n, err := days(r, 30)
	if err != nil {
		s.fail(w, "slo", err)
		return
	}
	out, err := SLOs(r.Context(), s.ops, time.Duration(n)*24*time.Hour, time.Now())
	if err != nil {
		s.fail(w, "slo", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// errHeld: the service has no error budget left, so its release waits.
type errHeld struct{ why string }

func (e errHeld) Error() string { return e.why }

// pace decides how a release of svc goes by its error budget: it returns the
// strategy, or errHeld. A reason to release all the same is written down.
func (s *server) pace(ctx context.Context, project string, svc compile.Service, req releaseReq) (string, error) {
	if s.ops == nil || svc.SLO == 0 || svc.PreviewPR != 0 || svc.Stable == nil || req.back {
		return req.strategy, nil
	}
	list, err := SLOs(ctx, s.ops, ops.SLOWindow, time.Now())
	if err != nil {
		return "", fmt.Errorf("read the error budget: %w", err)
	}
	id := project + "-" + svc.Name
	i := slices.IndexFunc(list, func(x ops.SLO) bool { return x.Service == id })
	if i < 0 {
		return req.strategy, nil
	}
	open, err := s.ops.OpenProblems(ctx)
	if err != nil {
		return "", fmt.Errorf("read the open problems: %w", err)
	}
	say := func(kind, msg string) {
		now := time.Now()
		evs, err := s.store.RecordEvents(ctx, []release.Event{{ID: fmt.Sprintf("%s-%s-%d", kind, id, now.UnixNano()), Service: id, Kind: kind, Message: msg, At: now.UTC()}})
		if err != nil {
			s.log.Error("record events", "err", err)
		} else if s.notifier != nil {
			s.notifier.Notify(evs)
		}
	}
	switch list[i].Pace(ops.Troubled(open, id)) {
	case ops.Wait:
		if req.override != "" {
			say(ops.KindOverridden, fmt.Sprintf("%s released with no error budget left, because: %s", req.image, req.override))
			break
		}
		why := fmt.Sprintf("%s has no error budget left, so %s waits. %s. Rolling back still works, and so does a release while the service has an open incident. To release it all the same: zyphron deploy %s/%s --image %s --override 'why'",
			id, req.image, list[i], project, svc.Name, req.image)
		if req.auto { // nobody is looking at the answer
			say(ops.KindHeld, why)
		}
		return "", errHeld{why}
	case ops.Slow:
		if usual := (plan.Service{Strategy: svc.Strategy, Replicas: svc.Replicas}).EffectiveStrategy(); req.strategy == "" && usual == plan.StrategyBlueGreen && svc.Port != 0 {
			if project == compile.SelfProject && svc.Name == compile.SelfService {
				break // it releases blue-green only
			}
			return plan.StrategyCanary, nil
		}
	}
	return req.strategy, nil
}

func isHeld(err error) bool {
	var h errHeld
	return errors.As(err, &h)
}
