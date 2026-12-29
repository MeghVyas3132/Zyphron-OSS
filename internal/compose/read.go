package compose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Source is what an import reads from Docker.
type Source interface {
	List(ctx context.Context) ([]runtime.Observed, error)
	Inspect(ctx context.Context, ref string) (runtime.Inspected, error)
	ImageDefaults(ctx context.Context, image string) (runtime.ImageDefaults, error)
}

const single = "container:"

// App is what o belongs to: its Compose project, or itself. It is "" for what
// Zyphron made, for jobs and for one-off `docker compose run`s.
func App(o runtime.Observed) string {
	l := o.Labels
	switch {
	case l[runtime.LabelManaged] == "true", l[runtime.LabelSystem] == "true", l[runtime.LabelJob] == "true", l[LabelOneOff] == "True":
		return ""
	case l[LabelProject] != "":
		return l[LabelProject]
	}
	return single + o.Name
}

// Apps groups the containers Zyphron did not make, by name.
func Apps(cs []runtime.Observed) []plan.ExistingApp {
	by := map[string]*plan.ExistingApp{}
	for _, o := range cs {
		app := App(o)
		if app == "" {
			continue
		}
		a := by[app]
		if a == nil {
			a = &plan.ExistingApp{App: app, Name: strings.TrimPrefix(app, single)}
			by[app] = a
		}
		a.Containers = append(a.Containers, plan.ContainerInfo{Name: o.Name, Image: o.Image, State: o.State, Status: o.Status})
	}
	out := []plan.ExistingApp{}
	for _, a := range by {
		slices.SortFunc(a.Containers, func(x, y plan.ContainerInfo) int { return strings.Compare(x.Name, y.Name) })
		out = append(out, *a)
	}
	slices.SortFunc(out, func(x, y plan.ExistingApp) int { return strings.Compare(x.Name+x.App, y.Name+y.App) })
	return out
}

// Read is an app's containers in full.
func Read(ctx context.Context, src Source, app string) ([]Found, error) {
	obs, err := src.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []Found
	for _, o := range obs {
		if app == "" || App(o) != app {
			continue
		}
		in, err := src.Inspect(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		def, err := src.ImageDefaults(ctx, in.ImageID)
		if err != nil {
			return nil, err
		}
		f := Found{Inspected: in, Image: def}
		if m, ok := src.(interface {
			MemoryMB(ctx context.Context, id string) (int, error)
		}); ok && in.Running && in.MemoryMB == 0 {
			f.UsedMB, _ = m.MemoryMB(ctx, in.ID) // without it the limit is a guess, which the proposal says
		}
		out = append(out, f)
	}
	return out, nil
}

// Call calls Zyphron's API. Its error has a Status() for a reply other than 2xx.
type Call func(ctx context.Context, method, path string, body, out any) error

// Apply creates the project, adopts first (services may reach the adopted
// containers on their networks), then sets and deploys each service. It may
// run again after it failed half-way.
func Apply(ctx context.Context, call Call, p Proposal, w io.Writer) error {
	if len(p.Unknown) > 0 {
		return fmt.Errorf("no container or Compose service is called %s", strings.Join(p.Unknown, ", "))
	}
	status := func(err error, code int) bool {
		var s interface{ Status() int }
		return errors.As(err, &s) && s.Status() == code
	}
	exists := func(err error) bool { return status(err, http.StatusConflict) }
	proj := "/v1/projects/" + url.PathEscape(p.Project)
	// Before anything changes: a service that is there already is the owner's,
	// unless an import that stopped half-way made it.
	done := map[string]bool{}
	for _, s := range p.Services {
		var rs []struct{ Image, Status string }
		err := call(ctx, "GET", proj+"/services/"+url.PathEscape(s.Name)+"/releases", nil, &rs)
		switch {
		case status(err, http.StatusNotFound):
		case err != nil:
			return err
		case len(rs) > 0 && rs[0].Image != s.Image:
			return fmt.Errorf("project %s already has a service %s, which runs something else: import into another project (nothing changed)", p.Project, s.Name)
		case len(rs) > 0:
			done[s.Name] = rs[0].Status == "promoted" || rs[0].Status == "releasing"
		}
	}
	if err := call(ctx, "POST", "/v1/projects", map[string]string{"name": p.Project}, nil); err != nil && (!exists(err) || !strings.Contains(err.Error(), "exists")) {
		return err // the address may be somebody else's
	}
	for _, a := range p.Adopt {
		if err := call(ctx, "POST", proj+"/adopted", map[string]string{"name": a.Container}, nil); err != nil {
			var have struct{ Adopted []plan.Adopted }
			if exists(err) && call(ctx, "GET", proj+"/adopted", nil, &have) != nil ||
				!slices.ContainsFunc(have.Adopted, func(x plan.Adopted) bool { return x.Name == a.Container }) {
				return fmt.Errorf("adopt %s: %w", a.Container, err)
			}
		}
		_, _ = fmt.Fprintf(w, "adopted %s\n", a.Container)
	}
	for _, s := range p.Services {
		body := struct {
			Port     int               `json:"port,omitempty"`
			Env      map[string]string `json:"env,omitempty"`
			Command  []string          `json:"command,omitempty"`
			Volumes  []plan.Mount      `json:"volumes,omitempty"`
			Networks []string          `json:"networks,omitempty"`
			MemoryMB int               `json:"memory_mb,omitempty"`
			CPUs     float64           `json:"cpus,omitempty"`
			Replicas int               `json:"replicas,omitempty"`
		}{s.Port, s.Env, s.Command, s.Volumes, s.Networks, s.MemoryMB, s.CPUs, s.Replicas}
		svc := proj + "/services/" + url.PathEscape(s.Name)
		if err := call(ctx, "PUT", svc, body, nil); err != nil {
			return fmt.Errorf("service %s: %w", s.Name, err)
		}
		if done[s.Name] {
			_, _ = fmt.Fprintf(w, "%s/%s runs the image of %s already\n", p.Project, s.Name, s.Container)
			continue
		}
		if err := call(ctx, "POST", svc+"/deploy", map[string]string{"image": s.Image}, nil); err != nil {
			return fmt.Errorf("deploy %s: %w", s.Name, err)
		}
		_, _ = fmt.Fprintf(w, "deploying %s/%s next to %s\n", p.Project, s.Name, s.Container)
	}
	return nil
}
