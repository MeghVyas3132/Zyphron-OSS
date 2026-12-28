package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// errInUse means an address already belongs to something.
var errInUse = errors.New("is in use")

var labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

func checkLabel(label string) error {
	if !labelRe.MatchString(label) {
		return fmt.Errorf("%w: %q cannot be an address: use up to 32 lowercase letters, digits and dashes, and no dash at either end", compile.ErrInvalid, label)
	}
	if compile.ReservedHost(label) {
		return fmt.Errorf("%w: addresses starting with pr-<n> are kept for pull request previews", compile.ErrInvalid)
	}
	return nil
}

// free checks that label is free for project. What Zyphron itself serves is
// always refused. With take, for an app that is being moved in, a name used
// outside Zyphron is not, nor one of the owner's plan: the project's route goes
// before that one, which answers again when the project gives the name back.
func (s *server) free(ctx context.Context, snap compile.Snapshot, label, project string, take bool) error {
	if err := checkLabel(label); err != nil {
		return err
	}
	host := s.pub.base.Host(label)
	if owner := compile.HostOwner(snap, s.pub.base, host, project); owner != "" {
		return fmt.Errorf("%s %w: %s answers there", host, errInUse, owner)
	}
	if host == s.pub.base.Dashboard && project != compile.SelfProject {
		return fmt.Errorf("%s %w: this dashboard answers there", host, errInUse)
	}
	if host == s.monitoringHost(ctx) {
		return fmt.Errorf("%s %w: Zyphron's monitoring answers there", host, errInUse)
	}
	if take {
		return nil
	}
	p, err := s.model.LatestPlan(ctx)
	if err != nil {
		s.log.Debug("no plan yet", "err", err)
	}
	for _, r := range ownerPart(p).Routes {
		if slices.Contains(r.Hosts, host) {
			return fmt.Errorf("%s %w: a route written by hand answers there", host, errInUse)
		}
	}
	if s.dns == nil {
		return nil
	}
	why, err := s.dns.InUse(ctx, host)
	if err != nil {
		return fmt.Errorf("%s %w, perhaps: Cloudflare could not be asked (%v)", host, errInUse, err)
	}
	if why != "" {
		return fmt.Errorf("%s %w outside Zyphron: %s", host, errInUse, why)
	}
	return nil
}

func (s *server) refuseAddress(w http.ResponseWriter, err error) {
	if errors.Is(err, errInUse) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	s.fail(w, "address", err)
}

// label is the project's name under the base domain.
func (s *server) label(ctx context.Context, project string) string {
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		s.log.Error("snapshot", "err", err)
		return project
	}
	return cmp.Or(projectOf(snap, project).Label(), project)
}

var notLabel = regexp.MustCompile(`[^a-z0-9]+`)

// Suggest turns a repository or a name into an address label.
func Suggest(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	l := strings.Trim(notLabel.ReplaceAllString(strings.ToLower(strings.TrimSuffix(name, ".git")), "-"), "-")
	if len(l) > 32 {
		l = strings.TrimRight(l[:32], "-")
	}
	if compile.ReservedHost(l) {
		l = "app-" + l
	}
	return l
}

type address struct {
	Subdomain string `json:"subdomain"`
	Host      string `json:"host"`
	Free      bool   `json:"free"`
	Why       string `json:"why,omitempty"` // why it is not free
}

// suggestAddress answers ?for=owner/repo with the first free address made from
// the repository's name, and ?name=shop with whether that one is free.
func (s *server) suggestAddress(w http.ResponseWriter, r *http.Request) {
	snap, err := s.model.Snapshot(r.Context())
	if err != nil {
		s.fail(w, "snapshot", err)
		return
	}
	name, from := r.URL.Query().Get("name"), r.URL.Query().Get("for")
	if name != "" {
		a := address{Subdomain: name, Host: s.pub.base.Host(name), Free: true}
		if err := s.free(r.Context(), snap, name, r.URL.Query().Get("project"), false); err != nil {
			a.Free, a.Why = false, strings.TrimPrefix(err.Error(), compile.ErrInvalid.Error()+": ")
		}
		writeJSON(w, http.StatusOK, a)
		return
	}
	base := Suggest(from)
	if base == "" {
		writeError(w, http.StatusBadRequest, "name or for is required")
		return
	}
	var last error
	for i := 1; i <= 5; i++ {
		l := base
		if i > 1 {
			l = fmt.Sprintf("%s-%d", strings.TrimRight(base[:min(len(base), 30)], "-"), i)
		}
		if last = s.free(r.Context(), snap, l, "", false); last == nil {
			writeJSON(w, http.StatusOK, address{Subdomain: l, Host: s.pub.base.Host(l), Free: true})
			return
		}
	}
	writeJSON(w, http.StatusOK, address{Subdomain: base, Host: s.pub.base.Host(base), Why: last.Error()})
}

type newProject struct {
	Name      string `json:"name"`
	Subdomain string `json:"subdomain,omitempty"`
	// Take the address although something outside Zyphron uses it.
	Take bool `json:"take,omitempty"`
}

func (s *server) createProject(w http.ResponseWriter, r *http.Request) {
	var body newProject
	if !decode(w, r, &body) {
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	if err := s.addProject(r.Context(), body); err != nil {
		s.refuseAddress(w, err)
		return
	}
	s.audit(r, "project.create", body)
	writeJSON(w, http.StatusCreated, map[string]string{"name": body.Name, "subdomain": cmp.Or(body.Subdomain, body.Name),
		"host": s.pub.base.Host(cmp.Or(body.Subdomain, body.Name))})
}

// addProject creates a project at a free address; the caller holds pub.mu.
func (s *server) addProject(ctx context.Context, p newProject) error {
	if compile.ReservedHost(p.Name) {
		return fmt.Errorf("%w: project names starting with pr-<n> are kept for pull request previews", compile.ErrInvalid)
	}
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		return err
	}
	for _, have := range snap.Projects {
		if have.Name == p.Name {
			return fmt.Errorf("project %s: %w", p.Name, compile.ErrExists)
		}
	}
	if labelRe.MatchString(p.Name) || p.Subdomain != "" { // a bad name is the store's to refuse
		if err := s.free(ctx, snap, cmp.Or(p.Subdomain, p.Name), "", p.Take); err != nil {
			return err
		}
	}
	if p.Subdomain == p.Name {
		p.Subdomain = ""
	}
	return s.model.CreateProjectAt(ctx, p.Name, p.Subdomain)
}

// setAddress moves a project to another address at once; the old one stops
// answering.
func (s *server) setAddress(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("p")
	var body struct {
		Subdomain string `json:"subdomain"`
		Take      bool   `json:"take"`
	}
	if !decode(w, r, &body) {
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	snap, err := s.model.Snapshot(r.Context())
	if err != nil {
		s.fail(w, "snapshot", err)
		return
	}
	i := slices.IndexFunc(snap.Projects, func(p compile.Project) bool { return p.Name == project })
	if i < 0 {
		writeError(w, http.StatusNotFound, "project "+project+" not found")
		return
	}
	was := snap.Projects[i]
	label := cmp.Or(body.Subdomain, project)
	if label != was.Label() {
		if err := s.free(r.Context(), snap, label, project, body.Take); err != nil {
			s.refuseAddress(w, err)
			return
		}
		stored := label
		if stored == project {
			stored = ""
		}
		if err := s.pub.check(r.Context(), func(sn *compile.Snapshot) {
			for j := range sn.Projects {
				if sn.Projects[j].Name == project {
					sn.Projects[j].Subdomain = stored
				}
			}
		}); err != nil {
			s.fail(w, "address", err)
			return
		}
		if err := s.model.SetSubdomain(r.Context(), project, stored); err != nil {
			s.fail(w, "address", err)
			return
		}
		if _, err := s.pub.publish(r.Context(), nil); err != nil {
			s.fail(w, "publish", fmt.Errorf("address changed, plan not published: %w", err))
			return
		}
		if cf, err := s.cloudflareClient(r.Context()); err == nil && was.Cloudflare {
			if err := s.proxyOwn(r.Context(), cf, s.pub.base.Host(label), true); err != nil {
				s.log.Error("cloudflare record", "err", err)
			}
		}
		s.dropRecord(r.Context(), s.pub.base.Host(was.Label()))
		s.audit(r, "project.address", map[string]string{"project": project, "from": was.Label(), "to": label})
	}
	writeJSON(w, http.StatusOK, address{Subdomain: label, Host: s.pub.base.Host(label), Free: true})
}

// createApp makes an app from a repository in one step: a project at its
// address, a service that builds the repository, and its first run. The build
// finds the port when none is given.
func (s *server) createApp(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Repo       string `json:"repo"`
		Branch     string `json:"branch"`
		Project    string `json:"project"`
		Service    string `json:"service"`
		Subdomain  string `json:"subdomain"`
		Port       int    `json:"port"`
		HealthPath string `json:"health_path"`
		Take       bool   `json:"take"`
	}
	if !decode(w, r, &b) {
		return
	}
	if s.github == nil {
		writeError(w, http.StatusConflict, "GitHub is off: it cannot reach this server. Give the dashboard a public address, or set ZYPHRON_PUBLIC_URL")
		return
	}
	if !github.ValidRepo(b.Repo) {
		writeError(w, http.StatusBadRequest, "repo must be owner/name")
		return
	}
	ctx := context.WithoutCancel(r.Context()) // a client that hangs up must not leave it half made
	if b.Branch == "" {
		repos, err := s.github.App.Repos(ctx)
		if err != nil {
			s.refuseRepos(w, err)
			return
		}
		i := slices.IndexFunc(repos, func(x github.Repo) bool { return strings.EqualFold(x.Name, b.Repo) })
		if i < 0 {
			writeError(w, http.StatusUnprocessableEntity, "the GitHub App is not installed on "+b.Repo)
			return
		}
		b.Repo, b.Branch = repos[i].Name, repos[i].DefaultBranch
	}
	if !validBranch(b.Branch) {
		writeError(w, http.StatusBadRequest, "branch is not a valid branch name")
		return
	}
	b.Service = cmp.Or(b.Service, "web")
	b.Project = cmp.Or(b.Project, Suggest(b.Repo))
	b.Subdomain = cmp.Or(b.Subdomain, b.Project)
	svc := compile.Service{Name: b.Service, Port: b.Port, Replicas: 1, HealthPath: b.HealthPath}
	if err := compile.CheckService(b.Project, svc); err != nil {
		s.fail(w, "create app", err)
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	if err := s.addProject(ctx, newProject{Name: b.Project, Subdomain: b.Subdomain, Take: b.Take}); err != nil {
		s.refuseAddress(w, err)
		return
	}
	id, err := func() (string, error) {
		if err := s.model.PutService(ctx, b.Project, svc); err != nil {
			return "", err
		}
		if b.Port == 0 {
			if err := s.model.AutoPort(ctx, b.Project, b.Service); err != nil {
				return "", err
			}
		}
		if err := s.github.Links.LinkRepo(ctx, b.Project, b.Service, b.Repo, b.Branch); err != nil {
			return "", err
		}
		return s.runs.Start(ctx, pipeline.Request{Project: b.Project, Service: b.Service, Trigger: "manual", Ref: b.Branch, Branch: b.Branch, Repo: b.Repo})
	}()
	if err != nil {
		if err2 := s.model.DeleteProject(ctx, b.Project); err2 != nil {
			s.log.Error("remove the half-made project", "project", b.Project, "err", err2)
		}
		s.fail(w, "create app", err)
		return
	}
	s.audit(r, "app.create", map[string]any{"project": b.Project, "repo": b.Repo, "branch": b.Branch, "address": b.Subdomain, "run": id})
	writeJSON(w, http.StatusCreated, map[string]string{"project": b.Project, "service": b.Service, "host": s.pub.base.Host(b.Subdomain), "run": id})
}
