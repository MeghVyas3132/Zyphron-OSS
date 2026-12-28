package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

// KindServiceDeleted is the feed event of a deleted service.
const KindServiceDeleted = "service.deleted"

// deleted is what a deletion did. Volumes hold data, so they always stay.
type deleted struct {
	Services    []string `json:"services"`
	KeptVolumes []string `json:"kept_volumes"`
	Revision    int64    `json:"revision"`
}

// deleteService removes a service: the agent stops its containers, its
// address and domains stop answering, its releases and variables are gone.
func (s *server) deleteService(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(context.WithoutCancel(r.Context())) // a client that hangs up must not leave it half done
	project, name := r.PathValue("p"), r.PathValue("s")
	s.delete(w, r, project, func(p compile.Project) ([]compile.Service, error) {
		var gone []compile.Service
		for _, x := range p.Services {
			if x.Name == name || x.PreviewOf == name {
				gone = append(gone, x)
			}
		}
		if !slices.ContainsFunc(gone, func(x compile.Service) bool { return x.Name == name }) {
			return nil, fmt.Errorf("service %s/%s: %w", project, name, compile.ErrNotFound)
		}
		return gone, nil
	}, func() error { return s.model.DeleteService(r.Context(), project, name) }, "service.delete", map[string]any{"project": project, "service": name})
}

// deleteProject removes a project with everything in it. Adopted containers
// are the owner's to release first: Zyphron did not create them.
func (s *server) deleteProject(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(context.WithoutCancel(r.Context()))
	project := r.PathValue("p")
	s.delete(w, r, project, func(p compile.Project) ([]compile.Service, error) {
		if len(p.Adopted) > 0 {
			var names []string
			for _, a := range p.Adopted {
				names = append(names, a.Name)
			}
			return nil, fmt.Errorf("%w: %s holds adopted containers (%s), which Zyphron did not create: `zyphron adopted forget` them first, they keep running",
				errRefused, project, strings.Join(names, ", "))
		}
		return p.Services, nil
	}, func() error { return s.model.DeleteProject(r.Context(), project) }, "project.delete", map[string]any{"project": project})
}

var errRefused = errors.New("refused")

func (s *server) delete(w http.ResponseWriter, r *http.Request, project string, pick func(compile.Project) ([]compile.Service, error),
	remove func() error, action string, detail map[string]any) {
	ctx := r.Context()
	refuse := func(why string) { writeError(w, http.StatusConflict, why) }
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		s.fail(w, "snapshot", err)
		return
	}
	i := slices.IndexFunc(snap.Projects, func(p compile.Project) bool { return p.Name == project })
	if i < 0 {
		writeError(w, http.StatusNotFound, "project "+project+" not found")
		return
	}
	gone, err := pick(snap.Projects[i])
	if err != nil {
		if why, ok := strings.CutPrefix(err.Error(), errRefused.Error()+": "); ok {
			refuse(why)
			return
		}
		s.fail(w, "delete", err)
		return
	}
	whole := action == "project.delete"
	names := s.ownNames(ctx, snap.Projects[i], gone, whole)
	is := func(x compile.Service) bool {
		return slices.ContainsFunc(gone, func(g compile.Service) bool { return g.Name == x.Name })
	}
	if project == compile.SelfProject && slices.ContainsFunc(gone, func(x compile.Service) bool { return x.Name == compile.SelfService }) {
		refuse("zyphron/server is Zyphron's own server: it cannot delete itself")
		return
	}
	if whole {
		for _, p := range snap.Projects {
			for _, x := range p.Services {
				if p.Name != project && slices.Contains(x.Networks, "project:"+project) {
					refuse(fmt.Sprintf("%s/%s is linked to %s's network: unlink it first", p.Name, x.Name, project))
					return
				}
			}
		}
	}
	// A route written by hand may still name it.
	if err := s.pub.check(ctx, func(snap *compile.Snapshot) {
		if whole {
			snap.Projects = slices.DeleteFunc(snap.Projects, func(p compile.Project) bool { return p.Name == project })
			return
		}
		for i := range snap.Projects {
			if snap.Projects[i].Name == project {
				snap.Projects[i].Services = slices.DeleteFunc(snap.Projects[i].Services, is)
			}
		}
	}); err != nil {
		s.fail(w, "delete", fmt.Errorf("nothing was deleted: %w", err))
		return
	}
	// Its runs first: one past its build would release to a service that is gone
	// (which the release refuses too).
	if s.runs != nil {
		if runs, err := s.runStore.Runs(ctx, project, 200); err != nil {
			s.log.Error("list runs", "err", err)
		} else {
			for _, run := range runs {
				if slices.ContainsFunc(gone, func(g compile.Service) bool { return g.Name == run.Service }) {
					s.runs.Cancel(run.ID)
				}
			}
		}
	}
	if err := remove(); err != nil {
		s.fail(w, "delete", err)
		return
	}
	rev, err := s.pub.publish(ctx, nil)
	if err != nil {
		s.fail(w, "publish", fmt.Errorf("deleted, but the plan was not published: %w", err))
		return
	}
	for _, n := range names {
		s.dropRecord(ctx, n)
	}
	out := deleted{Services: []string{}, KeptVolumes: []string{}, Revision: rev}
	now := time.Now().UTC()
	var evs []release.Event
	ids := map[string]bool{}
	for _, x := range gone {
		id := project + "-" + x.Name
		ids[id] = true
		out.Services = append(out.Services, x.Name)
		for _, v := range x.Volumes {
			if !strings.HasPrefix(v.Source, "/") && !slices.Contains(out.KeptVolumes, v.Source) {
				out.KeptVolumes = append(out.KeptVolumes, v.Source)
			}
		}
		evs = append(evs, release.Event{ID: fmt.Sprintf("deleted-%s-%d", id, now.UnixNano()), Service: id, Kind: KindServiceDeleted, At: now,
			Message: fmt.Sprintf("%s/%s was deleted", project, x.Name)})
	}
	evs = append(evs, s.closing(ctx, ids, "the service was deleted")...)
	if _, err := s.store.RecordEvents(ctx, evs); err != nil {
		s.log.Error("feed", "err", err)
	}
	if s.previewGoneHook != nil { // frees its images in the registry
		for _, x := range gone {
			go s.previewGoneHook(context.WithoutCancel(ctx), project, x.Name)
		}
	}
	detail["services"], detail["revision"] = out.Services, rev
	s.audit(r, action, detail)
	writeJSON(w, http.StatusOK, out)
}

// closing ends the open problems of services (or adopted containers) that are
// gone: nothing else ever would.
func (s *server) closing(ctx context.Context, ids map[string]bool, why string) []release.Event {
	if s.ops == nil {
		return nil
	}
	open, err := s.ops.OpenProblems(ctx)
	if err != nil {
		s.log.Error("open problems", "err", err)
	}
	var evs []release.Event
	for _, e := range open {
		if ids[e.Service] {
			problem, _, _ := ops.Problem(e.Kind)
			evs = append(evs, release.Event{ID: fmt.Sprintf("deleted-%d", e.Seq), Service: e.Service, Subject: e.Subject, Kind: problem + ".resolved",
				At: time.Now().UTC(), Message: why})
		}
	}
	return evs
}
