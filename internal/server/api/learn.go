package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

// LearnStore reads what learning learns from (db.DB satisfies it).
type LearnStore interface {
	SLOStore
	Metrics(ctx context.Context, subject string, from, to time.Time, step time.Duration) ([]plan.MetricPoint, error)
}

// LearnAll works out what every service that visitors reach has taught so far.
func LearnAll(ctx context.Context, st LearnStore, now time.Time) ([]ops.Learned, error) {
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	evs, err := st.IncidentEvents(ctx, now.Add(-ops.LearnFor))
	if err != nil {
		return nil, err
	}
	incidents, out := slices.Concat(ops.Incidents(evs), ops.Drills(evs)), []ops.Learned{}
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			if s.PreviewPR != 0 || s.Stable == nil {
				continue
			}
			id := p.Name + "-" + s.Name
			from := now.Add(-ops.LearnFor)
			if s.LearnSince.After(from) {
				from = s.LearnSince.Add(time.Hour) // the hour it was reset in is half old
			}
			hours, err := st.Metrics(ctx, plan.ServiceSubject(id), from, now, time.Hour)
			if err != nil {
				return nil, err
			}
			out = append(out, ops.Learn(id, hours, incidents, now))
		}
	}
	return out, nil
}

// RunLearner learns every hour and looks every five minutes whether what
// services do is unlike them, until ctx ends.
func (r Releaser) RunLearner(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	var learned time.Time
	for {
		now := time.Now()
		if now.Sub(learned) >= time.Hour {
			if err := r.s.learn(ctx, now); err == nil {
				learned = now
			} else if ctx.Err() == nil {
				r.s.log.Error("learning", "err", err)
			}
		}
		if err := r.s.unusual(ctx, now); err != nil && ctx.Err() == nil {
			r.s.log.Error("compare with what is usual", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *server) learn(ctx context.Context, now time.Time) error {
	if s.ops == nil {
		return nil
	}
	list, err := LearnAll(ctx, s.ops, now)
	if err != nil {
		return err
	}
	m := map[string]ops.Learned{}
	for _, l := range list {
		m[l.Service] = l
	}
	s.learned.Store(&m)
	return nil
}

// knows is what was last learned about service; its zero value knows nothing.
func (s *server) knows(service string) ops.Learned {
	if m := s.learned.Load(); m != nil {
		return (*m)[service]
	}
	return ops.Learned{}
}

// unusual reports services whose visitors stay away or whose memory only grows,
// and when that is over.
func (s *server) unusual(ctx context.Context, now time.Time) error {
	if s.ops == nil {
		return nil
	}
	snap, err := s.ops.Snapshot(ctx)
	if err != nil {
		return err
	}
	open, err := s.ops.OpenProblems(ctx)
	if err != nil {
		return err
	}
	is := func(id, kind string) bool {
		return slices.ContainsFunc(open, func(e compile.StoredEvent) bool { return e.Service == id && e.Kind == kind })
	}
	var evs []release.Event
	say := func(id, kind, msg string) {
		evs = append(evs, release.Event{ID: fmt.Sprintf("%s-%s-%d", kind, id, now.UnixNano()), Service: id, Kind: kind, Message: msg, At: now.UTC()})
	}
	known := map[string]bool{}
	for _, p := range snap.Projects {
		for _, svc := range p.Services {
			id := p.Name + "-" + svc.Name
			known[id] = true
			l := s.knows(id)
			if svc.PreviewPR != 0 || svc.Stable == nil {
				continue
			}
			if leaks := is(id, ops.KindLeak); l.LeakFull != nil && !leaks {
				msg := fmt.Sprintf("a copy's memory grew every day and was never given back; at this pace it reaches its limit around %s and is then killed. A release or restart starts it anew",
					l.LeakFull.Format("2 January"))
				if h, ok := l.Quietest(); ok {
					msg += fmt.Sprintf("; it is quietest at %02d:00 UTC", h)
				}
				say(id, ops.KindLeak, msg)
			} else if leaks && l.LeakFull == nil && s.learned.Load() != nil {
				say(id, ops.KindLeak+".resolved", "its memory stopped growing")
			}

			if svc.Port == 0 {
				continue
			}
			ps, err := s.ops.Metrics(ctx, plan.ServiceSubject(id), now.Add(-35*time.Minute), now, time.Minute)
			if err != nil {
				return err
			}
			got, minutes := 0, 0
			for _, m := range ps[max(0, len(ps)-30):] {
				got += m.Requests
				minutes++
			}
			missing, back, usual := l.Missing(got, now)
			switch low := is(id, ops.KindTrafficLow); {
			case missing && !low && minutes >= 28 && !is(id, "incident.service_down"): // that one already says why
				say(id, ops.KindTrafficLow, fmt.Sprintf("%d requests in half an hour where about %.0f are usual at this time. Zyphron sees nothing wrong with the app itself: look at its DNS, what links to it, or a page before it that fails", got, usual))
			case low && back:
				msg := "visitors are back"
				if usual == 0 {
					msg = "what is usual at this time is not known any more, so this is no longer watched"
				}
				say(id, ops.KindTrafficLow+".resolved", msg)
			}
		}
	}
	for _, e := range open {
		if (e.Kind == ops.KindLeak || e.Kind == ops.KindTrafficLow) && !known[e.Service] {
			say(e.Service, e.Kind+".resolved", "the service was removed")
		}
	}
	if len(evs) == 0 {
		return nil
	}
	fresh, err := s.store.RecordEvents(ctx, evs)
	if err != nil {
		return err
	}
	if s.notifier != nil {
		s.notifier.Notify(fresh)
	}
	return nil
}

// canJudge reports whether the usual visitors at this hour are enough to judge
// the first step of a canary by.
func canJudge(l ops.Learned, svc compile.Service, now time.Time) bool {
	pol := plan.DefaultReleasePolicy()
	if svc.Policy != nil {
		pol = *svc.Policy
	}
	rate, ok := l.At(now)
	return ok && len(pol.CanarySteps) > 0 && rate*float64(pol.CanarySteps[0])/100*pol.LowTrafficWait.D().Minutes() >= 2*float64(pol.MinSamples)
}

func (s *server) listLearned(w http.ResponseWriter, r *http.Request) {
	out, err := LearnAll(r.Context(), s.ops, time.Now())
	if err != nil {
		s.fail(w, "learned", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) forget(w http.ResponseWriter, r *http.Request) {
	project, name := r.PathValue("p"), r.PathValue("s")
	now := time.Now()
	if err := s.model.ForgetLearned(r.Context(), project, name, now); err != nil {
		s.fail(w, "forget", err)
		return
	}
	if err := s.learn(r.Context(), now); err != nil {
		s.fail(w, "forget", err)
		return
	}
	s.audit(r, "service.forget", map[string]any{"project": project, "service": name})
	w.WriteHeader(http.StatusNoContent)
}
