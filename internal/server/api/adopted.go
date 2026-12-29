package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// AdoptStore keeps adopted containers (db.DB satisfies it).
type AdoptStore interface {
	Adopt(ctx context.Context, project string, a plan.Adopted) error
	ListAdopted(ctx context.Context, project string) ([]plan.Adopted, error)
	RecordAdopted(ctx context.Context, seen map[string]plan.ObservedAdopted) (bool, error)
	ForgetAdopted(ctx context.Context, project, name string) error
}

func (s *server) adopt(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("p")
	var a plan.Adopted
	if !decode(w, r, &a) {
		return
	}
	a.Project, a.ID, a.Spec, a.Networks = project, "", nil, nil // recorded from the agent's report, not given
	// The plan's own rules decide what a valid adopted container is.
	if err := (plan.Plan{Adopted: []plan.Adopted{a}}).Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	// A name that something in the plan has would keep every later plan from
	// being published. One already adopted is the store's to refuse.
	if err := s.pub.check(r.Context(), func(snap *compile.Snapshot) {
		for _, p := range snap.Projects {
			if slices.ContainsFunc(p.Adopted, func(x plan.Adopted) bool { return x.Name == a.Name }) {
				return
			}
		}
		for i := range snap.Projects {
			if snap.Projects[i].Name == project {
				snap.Projects[i].Adopted = append(snap.Projects[i].Adopted, a)
			}
		}
	}); err != nil {
		s.fail(w, "adopt", fmt.Errorf("%s was not adopted: %w", a.Name, err))
		return
	}
	if err := s.adopted.Adopt(r.Context(), project, a); err != nil {
		s.fail(w, "adopt", err)
		return
	}
	if _, err := s.pub.publish(r.Context(), nil); err != nil {
		s.fail(w, "publish", fmt.Errorf("container adopted, plan not published: %w", err))
		return
	}
	s.audit(r, "adopted.add", map[string]any{"project": project, "name": a.Name})
	writeJSON(w, http.StatusCreated, a)
}

func (s *server) listAdopted(w http.ResponseWriter, r *http.Request) {
	list, err := s.adopted.ListAdopted(r.Context(), r.PathValue("p"))
	if err != nil {
		s.fail(w, "list adopted", err)
		return
	}
	if list == nil {
		list = []plan.Adopted{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"adopted": list})
}

func (s *server) forgetAdopted(w http.ResponseWriter, r *http.Request) {
	project, name := r.PathValue("p"), r.PathValue("name")
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	if err := s.pub.check(r.Context(), func(snap *compile.Snapshot) {
		for i, p := range snap.Projects {
			if p.Name == project {
				snap.Projects[i].Adopted = slices.DeleteFunc(slices.Clone(p.Adopted), func(a plan.Adopted) bool { return a.Name == name })
			}
		}
	}); err != nil {
		s.fail(w, "forget adopted", fmt.Errorf("nothing changed; take %s out of the plan's routes first (zyphron plan apply): %w", name, err))
		return
	}
	if err := s.adopted.ForgetAdopted(r.Context(), project, name); err != nil {
		s.fail(w, "forget adopted", err)
		return
	}
	if _, err := s.pub.publish(r.Context(), nil); err != nil {
		s.fail(w, "publish", fmt.Errorf("container forgotten, plan not published: %w", err))
		return
	}
	if evs := s.closing(r.Context(), map[string]bool{project + "-" + name: true}, "Zyphron does not look after it any more"); len(evs) > 0 {
		if _, err := s.store.RecordEvents(r.Context(), evs); err != nil {
			s.log.Error("feed", "err", err)
		}
	}
	s.audit(r, "adopted.forget", map[string]any{"project": project, "name": name})
	w.WriteHeader(http.StatusNoContent)
}

// recordAdopted stores what the agent first found adopted containers running
// and publishes a plan carrying it, so the agent can check for drift.
func (s *server) recordAdopted(ctx context.Context, seen map[string]plan.ObservedAdopted) error {
	if s.adopted == nil || len(seen) == 0 {
		return nil
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	changed, err := s.adopted.RecordAdopted(ctx, seen)
	if err != nil || !changed {
		return err
	}
	_, err = s.pub.publish(ctx, nil)
	return err
}
