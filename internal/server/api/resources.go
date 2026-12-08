package api

import (
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// KindResourceRaised is the feed kind of a memory limit the OOM rule raised.
const KindResourceRaised = "resource.raised"

// raiseMemory is the agent's OOM rule asking for more memory for a service.
// The server stays the judge: the raise must stay under the service's ceiling
// and fit in the memory it may hand out. A refusal (409) is the agent's cue to
// open an incident instead.
func (s *server) raiseMemory(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Service  string `json:"service"` // plan service ID, <project>-<service>
		MemoryMB int    `json:"memory_mb"`
		Why      string `json:"why"`
	}
	if !decode(w, r, &b) {
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	snap, err := s.model.Snapshot(r.Context())
	if err != nil {
		s.fail(w, "snapshot", err)
		return
	}
	var project string
	var cur *compile.Service
	for i := range snap.Projects {
		for j := range snap.Projects[i].Services {
			svc := &snap.Projects[i].Services[j]
			if (plan.Service{Project: snap.Projects[i].Name, Name: svc.Name}).ID() == b.Service {
				project, cur = snap.Projects[i].Name, svc
			}
		}
	}
	if cur == nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no service %q", b.Service))
		return
	}
	base := s.pub.base
	was, ceiling := compile.Memory(*cur, base), compile.MaxMemory(*cur, base, s.allocMB)
	if b.MemoryMB <= was {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("%d MB is not a raise: %s has %d MB", b.MemoryMB, b.Service, was))
		return
	}
	if was >= ceiling {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s is at its ceiling of %d MB (max_memory_mb)", b.Service, ceiling))
		return
	}
	b.MemoryMB = min(b.MemoryMB, ceiling) // the last step stops at the ceiling
	// One raise an hour, kept here rather than in the agent, which forgets on restart.
	if at, ok, err := s.model.LastEventAt(r.Context(), b.Service, KindResourceRaised); err != nil {
		s.fail(w, "last raise", err)
		return
	} else if ok && time.Since(at) < time.Hour {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s was raised at %s; at most one raise an hour", b.Service, at.UTC().Format(time.RFC3339)))
		return
	}
	if s.allocMB > 0 {
		trial := snap
		trial.Projects = slices.Clone(snap.Projects)
		for i := range trial.Projects {
			trial.Projects[i].Services = slices.Clone(trial.Projects[i].Services)
		}
		if t, ok := findService(trial, project, cur.Name); ok {
			t.MemoryMB = b.MemoryMB
		}
		if err := compile.Fits(trial, s.allocMB, base); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
	}
	if err := s.model.SetMemory(r.Context(), project, cur.Name, b.MemoryMB, ceiling); err != nil {
		s.fail(w, "raise memory", err)
		return
	}
	if _, err := s.pub.publish(r.Context(), nil); err != nil {
		s.fail(w, "publish", err)
		return
	}
	ev := release.Event{ID: fmt.Sprintf("%s-mem-%d-%d", b.Service, b.MemoryMB, time.Now().UnixNano()), Service: b.Service,
		Kind: KindResourceRaised, At: time.Now().UTC(),
		Message: fmt.Sprintf("memory limit raised from %d MB to %d MB (ceiling %d MB): %s", was, b.MemoryMB, ceiling, b.Why)}
	fresh, err := s.store.RecordEvents(r.Context(), []release.Event{ev})
	if err != nil {
		s.log.Error("record raise", "err", err)
	} else if s.notifier != nil {
		s.notifier.Notify(fresh)
	}
	writeJSON(w, http.StatusOK, map[string]any{"service": b.Service, "memory_mb": b.MemoryMB, "ceiling_mb": ceiling})
}
