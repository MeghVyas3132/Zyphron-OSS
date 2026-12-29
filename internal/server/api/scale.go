package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

// RunScaler looks every minute whether services need more or fewer copies, until
// ctx ends.
func (r Releaser) RunScaler(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := r.s.scale(ctx, time.Now()); err != nil && ctx.Err() == nil {
				r.s.log.Error("autoscaling", "err", err)
			}
		}
	}
}

// scale applies the scaling rules once.
func (s *server) scale(ctx context.Context, now time.Time) error {
	if s.ops == nil {
		return nil
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		return err
	}
	open, err := s.ops.OpenProblems(ctx)
	if err != nil {
		return err
	}
	host, err := s.hostLoad(ctx, now)
	if err != nil {
		return err
	}
	var evs []release.Event
	say := func(id, kind, msg string, nums map[string]float64) {
		evs = append(evs, release.Event{ID: fmt.Sprintf("%s-%s-%d", kind, id, now.UnixNano()), Service: id, Kind: kind, Message: msg, Numbers: nums, At: now.UTC()})
	}
	is := func(id, kind string) bool {
		return slices.ContainsFunc(open, func(e compile.StoredEvent) bool { return e.Service == id && e.Kind == kind })
	}
	changed := false
	known := map[string]bool{}
	for i := range snap.Projects {
		for j := range snap.Projects[i].Services {
			project, svc := snap.Projects[i].Name, &snap.Projects[i].Services[j]
			id := project + "-" + svc.Name
			known[id] = true
			if svc.PreviewPR != 0 || svc.Port == 0 || svc.Stable == nil {
				continue
			}
			ps, err := s.ops.Metrics(ctx, plan.ServiceSubject(id), now.Add(-12*time.Minute), now, time.Minute)
			if err != nil {
				return err
			}
			l := ops.Load{Copies: svc.Copies(), Min: max(svc.Replicas, 1), Max: svc.MaxReplicas, CPUs: compile.CPUs(*svc), Minutes: ps, Changed: svc.ScaledAt, Now: now}
			to, why := l.Want()
			// Ready before the usual rush, not two minutes into it.
			if ahead := min(s.knows(id).Ahead(now, l.CPUs), svc.MaxReplicas); ahead > l.Copies && to <= l.Copies {
				to, why = ahead, "its usual visitors at this hour need them soon"
			} else if ahead == l.Copies && to < l.Copies {
				to, why = l.Copies, ""
			}
			stuck := "" // why it cannot grow
			switch {
			case svc.Candidate != nil || is(id, "incident.service_down") || is(id, "incident.copy_down"):
				continue // a release or the caretaker is at work; their numbers mislead
			case l.Copies > l.Min && s.allocMB > 0 && compile.Room(snap, s.allocMB, s.pub.base) != nil:
				to, why = l.Copies-1, "another app may need its memory" // it was only lent
			case to > l.Copies && svc.MaxReplicas <= l.Copies:
				to, stuck = l.Copies, "it runs as many copies as it may"
			case to > l.Copies:
				to, stuck = s.possible(snap, svc, min(to, svc.MaxReplicas), host)
			}
			if to != l.Copies {
				if err := s.model.SetScaled(ctx, project, svc.Name, to, now); err != nil {
					return err
				}
				kind := ops.KindScaleUp
				if to < l.Copies {
					kind = ops.KindScaleDown
				}
				say(id, kind, fmt.Sprintf("from %s to %d: %s", copies(l.Copies), to, why), map[string]float64{"copies": float64(to), "copies_before": float64(l.Copies)})
				svc.Scaled, svc.ScaledAt = to, now // the next service sees the memory it took
				changed = true
			}
			switch {
			case is(id, ops.KindOverloaded):
				if to > l.Copies || l.Eased() {
					say(id, ops.KindOverloaded+".resolved", "it has CPU to spare again", nil)
				}
			case l.Full() && to <= l.Copies:
				if stuck == "" {
					stuck = "it runs as many copies as it may"
				}
				say(id, ops.KindOverloaded, fmt.Sprintf("%s used all of the CPU it may for ten minutes and cannot grow: %s. Allow more with: zyphron services set %s/%s --max-replicas %d (or a higher --cpus)",
					copies(l.Copies), stuck, project, svc.Name, l.Copies+2), nil)
			}
		}
	}
	for _, e := range open {
		if e.Kind == ops.KindOverloaded && !known[e.Service] {
			say(e.Service, ops.KindOverloaded+".resolved", "the service was removed", nil)
		}
	}
	var perr error
	if changed {
		_, perr = s.pub.publish(ctx, nil)
	}
	if len(evs) > 0 {
		fresh, err := s.store.RecordEvents(ctx, evs)
		if err != nil {
			return errors.Join(perr, err)
		}
		if s.notifier != nil {
			s.notifier.Notify(fresh)
		}
	}
	return perr
}

func copies(n int) string {
	if n == 1 {
		return "1 copy"
	}
	return fmt.Sprintf("%d copies", n)
}

// hostLoad is what the machine has left.
type hostLoad struct {
	plan.HostReading
	cpu float64 // cores in use
}

func (s *server) hostLoad(ctx context.Context, now time.Time) (h hostLoad, err error) {
	st, err := s.ops.AgentStatus(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, nil
	} else if err != nil {
		return h, err
	}
	if st.Host != nil {
		h.HostReading = *st.Host
	}
	ps, err := s.ops.Metrics(ctx, plan.SubjectHost, now.Add(-4*time.Minute), now, time.Minute)
	if len(ps) > 0 {
		h.cpu = ps[len(ps)-1].CPU
	}
	return h, err
}

// possible is how many of the copies wanted there can be: what the memory
// handed out, the memory that is really free and the machine's CPU allow.
func (s *server) possible(snap compile.Snapshot, svc *compile.Service, want int, h hostLoad) (int, string) {
	now := svc.Copies()
	if h.CPUs > 0 && h.cpu >= 0.85*float64(h.CPUs) {
		return now, "the server's own CPU is used up, and more copies would only share it"
	}
	was := svc.Scaled
	defer func() { svc.Scaled = was }()
	why := ""
	for to := want; to > now; to-- {
		svc.Scaled = to
		if need := uint64(to-now) * uint64(compile.Memory(*svc, s.pub.base)) << 20; h.MemoryTotal > 0 && h.MemoryAvailable < need+h.MemoryTotal/10 { //nolint:gosec // small and positive
			why = "the server has too little free memory"
			continue
		}
		if s.allocMB > 0 {
			if err := compile.Room(snap, s.allocMB, s.pub.base); err != nil {
				why = err.Error()
				continue
			}
		}
		return to, ""
	}
	return now, why
}
