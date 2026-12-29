package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// existingApp is an app Zyphron did not start, and the projects that look
// after a container of it already.
type existingApp struct {
	plan.ExistingApp
	Projects []string `json:"projects"`
}

// listExisting is what runs here without Zyphron (asked of the agent).
func (s *server) listExisting(w http.ResponseWriter, r *http.Request) {
	a, err := s.asks.ask(r.Context(), plan.Ask{Existing: &plan.ExistingAsk{}})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	adopted, err := s.adopted.ListAdopted(r.Context(), "")
	if err != nil {
		s.fail(w, "list adopted", err)
		return
	}
	out := []existingApp{}
	for _, x := range a.Existing {
		e := existingApp{ExistingApp: x, Projects: []string{}}
		for _, c := range x.Containers {
			for _, ad := range adopted {
				if ad.Name == c.Name && !slices.Contains(e.Projects, ad.Project) {
					e.Projects = append(e.Projects, ad.Project)
				}
			}
		}
		out = append(out, e)
	}
	writeJSON(w, http.StatusOK, out)
}

// Import is what an import of an existing app would do. Variables are only
// named: their values are secrets.
type Import struct {
	Project  string          `json:"project"`
	Services []ImportService `json:"services"`
	Adopt    []ImportAdopt   `json:"adopt"`
	Notes    []string        `json:"notes"`
}

// ImportService is a container that starts again as a service.
type ImportService struct {
	Name      string       `json:"name"`
	Container string       `json:"container"`
	Port      int          `json:"port,omitempty"`
	Env       []string     `json:"env"`
	Command   []string     `json:"command,omitempty"`
	Volumes   []plan.Mount `json:"volumes,omitempty"`
	Networks  []string     `json:"networks,omitempty"`
	MemoryMB  int          `json:"memory_mb,omitempty"`
	CPUs      float64      `json:"cpus,omitempty"`
	Replicas  int          `json:"replicas,omitempty"`
}

// ImportAdopt is a container that stays as it is.
type ImportAdopt struct {
	Container string `json:"container"`
	Why       string `json:"why"`
}

func (s *server) propose(ctx context.Context, app, into string, o compose.Overrides) (compose.Proposal, error) {
	a, err := s.asks.ask(ctx, plan.Ask{Existing: &plan.ExistingAsk{App: app}})
	if err != nil {
		return compose.Proposal{}, err
	}
	var found []compose.Found
	if len(a.Found) > 0 {
		if err := json.Unmarshal(a.Found, &found); err != nil {
			return compose.Proposal{}, err
		}
	}
	if into == "" {
		into = compose.ProjectName(strings.TrimPrefix(app, "container:"))
	}
	p := compose.Propose(into, found, o)
	if len(found) > 0 && len(p.Unknown) > 0 {
		return p, fmt.Errorf("%w: no container or Compose service is called %s", compile.ErrInvalid, strings.Join(p.Unknown, ", "))
	}
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		return p, err
	}
	for _, x := range p.Services {
		if have, ok := findService(snap, into, x.Name); ok {
			if r := cmp.Or(have.Candidate, have.Stable); r != nil && r.Image != x.Image {
				p.Notes = append([]string{fmt.Sprintf("Project %s already has a service %s, which runs something else: choose another project", into, x.Name)}, p.Notes...)
			}
		}
	}
	return p, nil
}

func imported(p compose.Proposal) Import {
	out := Import{Project: p.Project, Services: []ImportService{}, Adopt: []ImportAdopt{}, Notes: append([]string{}, p.Notes...)}
	for _, x := range p.Services {
		out.Services = append(out.Services, ImportService{Name: x.Name, Container: x.Container, Port: x.Port,
			Env: append([]string{}, slices.Sorted(maps.Keys(x.Env))...), Command: x.Command, Volumes: x.Volumes, Networks: x.Networks, MemoryMB: x.MemoryMB, CPUs: x.CPUs, Replicas: x.Replicas})
	}
	for _, x := range p.Adopt {
		out.Adopt = append(out.Adopt, ImportAdopt{Container: x.Container, Why: x.Why})
	}
	return out
}

// proposeImport tells what importing an app would do. It changes nothing.
func (s *server) proposeImport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p, err := s.propose(r.Context(), r.PathValue("app"), q.Get("into"), compose.Overrides{Adopt: q["adopt"], Service: q["service"]})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	if len(p.Services)+len(p.Adopt)+len(p.Notes) == 0 {
		writeError(w, http.StatusNotFound, "no such app runs here without Zyphron")
		return
	}
	writeJSON(w, http.StatusOK, imported(p))
}

// importApp brings an app in: stateless containers start again as services
// next to the old ones, the others are adopted. No running container stops.
func (s *server) importApp(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Into string `json:"into"`
		compose.Overrides
	}
	if !decode(w, r, &q) {
		return
	}
	p, err := s.propose(r.Context(), r.PathValue("app"), q.Into, q.Overrides)
	if err != nil {
		s.askFailed(w, err)
		return
	}
	if len(p.Services)+len(p.Adopt) == 0 {
		writeError(w, http.StatusNotFound, "nothing of that app runs here without Zyphron")
		return
	}
	// Half an import is worse than one the owner's closed page did not see end.
	ctx := context.WithoutCancel(r.Context())
	if err := compose.Apply(ctx, s.call, p, io.Discard); err != nil {
		code := http.StatusInternalServerError
		if c := (callError{}); errors.As(err, &c) && c.code < 500 {
			code = http.StatusUnprocessableEntity
		}
		writeError(w, code, "stopped half-way, and safe to run again: "+err.Error())
		return
	}
	s.audit(r, "app.import", map[string]any{"app": r.PathValue("app"), "project": p.Project})
	writeJSON(w, http.StatusAccepted, imported(p))
}

type callError struct {
	code int
	msg  string
}

// Status is the refused call's HTTP status.
func (e callError) Status() int   { return e.code }
func (e callError) Error() string { return e.msg }

// call is a request to this server's own API.
func (s *server) call(ctx context.Context, method, path string, body, out any) error {
	code, b := Call(ctx, s.self, method, path, body)
	if code/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		return callError{code, e.Error}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// powerContainer stops or starts a container Zyphron did not make.
func (s *server) powerContainer(start bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		q := plan.PowerAsk{Container: name, Start: start}
		if !start {
			// What Zyphron looks after may be serving visitors.
			adopted, err := s.adopted.ListAdopted(r.Context(), "")
			if err != nil {
				s.fail(w, "list adopted", err)
				return
			}
			for _, a := range adopted {
				if a.Name == name {
					writeError(w, http.StatusConflict, "it is adopted by the project "+a.Project+": release it there first")
					return
				}
				q.Adopted = append(q.Adopted, plan.Adopted{Project: a.Project, Name: a.Name, ID: a.ID, ComposeProject: a.ComposeProject, ComposeService: a.ComposeService})
			}
		}
		if _, err := s.asks.ask(r.Context(), plan.Ask{Power: &q}); err != nil {
			s.askFailed(w, err)
			return
		}
		s.audit(r, map[bool]string{true: "container.start", false: "container.stop"}[start], map[string]any{"container": name})
		w.WriteHeader(http.StatusNoContent)
	}
}
