package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/explain"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
)

// Model is the project model (projects, services, releases) behind deploys.
type Model interface {
	CreateProjectAt(ctx context.Context, name, subdomain string) error
	SetSubdomain(ctx context.Context, project, subdomain string) error
	AutoPort(ctx context.Context, project, service string) error
	PutService(ctx context.Context, project string, s compile.Service) error
	DeleteService(ctx context.Context, project, name string) error // with its previews
	DeleteProject(ctx context.Context, name string) error
	CreateRelease(ctx context.Context, project, service, image, strategy string) (string, error)
	SetAction(ctx context.Context, project, service, action string) (int64, error)
	Snapshot(ctx context.Context) (compile.Snapshot, error)
	Releases(ctx context.Context, project, service string) ([]compile.ReleaseRecord, error)
	EventsAfter(ctx context.Context, after int64, limit int) ([]compile.StoredEvent, error)
	LatestPlan(ctx context.Context) (plan.Plan, error)
	SetScaled(ctx context.Context, project, service string, copies int, at time.Time) error
	ForgetLearned(ctx context.Context, project, service string, at time.Time) error
	SetMemory(ctx context.Context, project, service string, mb, ceilingMB int) error
	// LastEventAt is when service last had an event of kind (ok false: never).
	LastEventAt(ctx context.Context, service, kind string) (at time.Time, ok bool, err error)
}

// Config configures the API.
type Config struct {
	Done          <-chan struct{} // closed when the server stops: ends long polls
	Store         Store
	Model         Model // nil: no project API (plans only)
	Base          compile.Base
	AllocatableMB int // memory the server may hand out to app containers; 0 disables admission
	Notifier      Notifier
	Jobs          JobStore // nil: no job API
	Runs          Runner   // nil: no pipeline API
	RunStore      RunStore
	GitHub        *GitHubConfig    // nil: no GitHub routes
	Domains       DomainStore      // nil: no custom domain API (needs Model)
	Adopted       AdoptStore       // nil: no adopted containers (needs Model)
	DNS           *dnsconn.Conn    // the connection to Cloudflare; nil: none can be made
	Email         *mailconf.Store  // nil: email cannot be set up here
	Explain       *explain.Store   // nil: no language model can be connected
	Monitoring    *MonitoringStore // nil: the monitoring programs cannot be turned on (needs Ops)
	Ops           OpsStore         // nil: no status, incidents and report (needs Model)
	// PreviewGone runs (in the background) after a preview or service is removed:
	// deleting its images.
	PreviewGone func(ctx context.Context, project, service string)
	// AfterPromotion runs (in the background, one at a time) after a release is
	// promoted: image retention.
	AfterPromotion func(ctx context.Context)
	Log            *slog.Logger
}

// Notifier is told about agent events stored for the first time.
type Notifier interface {
	Notify(evs []release.Event)
}

// publisher recompiles the plan whenever the model changes. One change at a
// time: the plan is read, merged and stored under mu.
type publisher struct {
	mu         sync.Mutex
	store      Store
	model      Model
	base       compile.Base
	dns        *dnsconn.Conn
	monitoring *MonitoringStore
	// behind: the database has changes the agent's plan does not.
	behind atomic.Bool
}

// ownerPart is what the owner wrote by hand: everything but the compiled
// services and the routes to them.
func ownerPart(p plan.Plan) plan.Plan {
	compiled := map[string]bool{}
	for _, s := range p.Services {
		compiled[s.ID()] = true
	}
	out := plan.Plan{Containers: p.Containers, Networks: p.Networks}
	for _, r := range p.Routes {
		if !slices.ContainsFunc(r.Upstreams, func(u plan.Upstream) bool { return compiled[u.Service] }) {
			out.Routes = append(out.Routes, r)
		}
	}
	return out
}

// merge puts the compiled routes first: Caddy takes the first that matches, so
// a project's domain takes a host over from the owner's plan, and gives it
// back when it is removed.
func merge(owner, compiled plan.Plan) plan.Plan {
	out := plan.Plan{Containers: owner.Containers, Services: compiled.Services, Adopted: compiled.Adopted, ProjectNetworks: compiled.ProjectNetworks,
		Routes: append(slices.Clone(compiled.Routes), owner.Routes...), Networks: slices.Clone(owner.Networks)}
	for _, n := range compiled.Networks {
		if n != "" && !slices.Contains(out.Networks, n) {
			out.Networks = append(out.Networks, n)
		}
	}
	return out
}

// closePaths makes the path rules to a service that is not in the plan answer
// 503, and lists them: such a service's first release failed, or its preview is
// gone, and that must not keep every other project's plan from being stored.
func closePaths(owner plan.Plan, compiled *plan.Plan) []string {
	known := map[string]bool{}
	for _, c := range owner.Containers {
		known[c.Service] = true
	}
	for _, a := range compiled.Adopted {
		known[a.Name] = true
	}
	for _, s := range compiled.Services {
		known[s.ID()] = true
	}
	var closed []string
	for i, r := range compiled.Routes {
		if r.HTTP == nil {
			continue
		}
		h := *r.HTTP // the model's own stays as it is
		h.Paths = slices.Clone(h.Paths)
		for j, x := range h.Paths {
			if x.Service != "" && !known[x.Service] {
				h.Paths[j] = plan.PathRule{Path: x.Path, Status: http.StatusServiceUnavailable}
				closed = append(closed, fmt.Sprintf("path %s of %s goes to %q", x.Path, r.Upstreams[0].Service, x.Service))
			}
		}
		compiled.Routes[i].HTTP = &h
	}
	return closed
}

// build returns the plan the model and owner part give, after edit changes
// the snapshot (to check a change before it is stored), and the path rules it
// had to close. owner nil means the owner part of the latest plan.
func (pb *publisher) build(ctx context.Context, owner *plan.Plan, edit func(*compile.Snapshot)) (plan.Plan, []string, error) {
	if owner == nil {
		var o plan.Plan
		rev, err := pb.store.LatestRevision(ctx)
		if err != nil {
			return plan.Plan{}, nil, err
		}
		if rev > 0 {
			latest, err := pb.model.LatestPlan(ctx)
			if err != nil {
				return plan.Plan{}, nil, err
			}
			o = ownerPart(latest)
		}
		owner = &o
	}
	snap, err := pb.model.Snapshot(ctx)
	if err != nil {
		return plan.Plan{}, nil, err
	}
	if edit != nil {
		edit(&snap)
	}
	compiled := compile.Compile(snap, pb.base)
	closed := closePaths(*owner, &compiled)
	out := merge(*owner, compiled)
	if pb.dns != nil {
		if out.DNS, err = pb.dns.Plan(ctx); err != nil {
			return plan.Plan{}, nil, err
		}
	}
	if out.Monitoring, err = pb.monitoringPlan(ctx); err != nil {
		return plan.Plan{}, nil, err
	}
	if out.Monitoring != nil {
		tellApps(out.Services)
	}
	if h := pb.base.Dashboard; h != "" {
		// www needs a certificate too: only where one covers every name.
		out.Dashboard = &plan.Dashboard{Host: h, WWW: h == pb.base.Domain && out.DNS != nil && out.DNS.Domain == h}
	}
	return out, closed, nil
}

// check validates the plan a change would produce, before it is stored.
func (pb *publisher) check(ctx context.Context, edit func(*compile.Snapshot)) error {
	p, closed, err := pb.build(ctx, nil, edit)
	if err != nil {
		return err
	}
	if len(closed) > 0 {
		_, before, err := pb.build(ctx, nil, nil)
		if err != nil {
			return err
		}
		for _, c := range closed {
			if !slices.Contains(before, c) {
				return fmt.Errorf("%w: %s, which is no adopted container or service with a release", compile.ErrInvalid, c)
			}
		}
	}
	if err := pb.noNewClash(ctx, edit); err != nil {
		return err
	}
	if err := p.Validate(); err != nil {
		return fmt.Errorf("%w: %v", compile.ErrInvalid, err)
	}
	return nil
}

// noNewClash refuses an edit that would give a host to two services (the
// compiler routes it to the first); clashes already there are not the edit's.
func (pb *publisher) noNewClash(ctx context.Context, edit func(*compile.Snapshot)) error {
	if edit == nil {
		return nil
	}
	before, err := pb.model.Snapshot(ctx)
	if err != nil {
		return err
	}
	after, err := pb.model.Snapshot(ctx)
	if err != nil {
		return err
	}
	edit(&after)
	old := map[compile.Clash]bool{}
	for _, c := range compile.HostClashes(before, pb.base) {
		old[c] = true
	}
	for _, c := range compile.HostClashes(after, pb.base) {
		if !old[c] {
			return fmt.Errorf("%w: %s would answer at %s, which %s already does; rename the project or service",
				compile.ErrInvalid, c.Dropped, c.Host, c.Kept)
		}
	}
	return nil
}

// publish stores the plan for the current model as the next revision.
// When it cannot (the database restarts, its disk is full, the caller went
// away), what was saved before it still has to reach the agent: see KeepPublished.
func (pb *publisher) publish(ctx context.Context, owner *plan.Plan) (rev int64, err error) {
	defer func() { pb.settle(err) }()
	p, _, err := pb.build(ctx, owner, nil)
	if err != nil {
		return 0, err
	}
	if err := p.Validate(); err != nil {
		return 0, fmt.Errorf("%w: %v", compile.ErrInvalid, err)
	}
	return pb.store.PutPlan(ctx, p)
}

// settle notes whether the agent's plan is behind the database. A model that
// makes no valid plan does not get better by trying again.
func (pb *publisher) settle(err error) {
	pb.behind.Store(err != nil && !errors.Is(err, compile.ErrInvalid))
}

// findService returns the service and whether it exists.
func findService(snap compile.Snapshot, project, name string) (*compile.Service, bool) {
	for i := range snap.Projects {
		if snap.Projects[i].Name != project {
			continue
		}
		for j := range snap.Projects[i].Services {
			if snap.Projects[i].Services[j].Name == name {
				return &snap.Projects[i].Services[j], true
			}
		}
	}
	return nil, false
}

func (s *server) fail(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, compile.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, compile.ErrExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, compile.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.log.Error(op, "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func (s *server) audit(r *http.Request, action string, detail any) {
	if err := s.store.Audit(r.Context(), "owner", action, detail); err != nil {
		s.log.Error("audit", "err", err)
	}
}

// putService creates a service or changes the fields the body names; fields
// left out keep their value. Port and replicas apply to running versions at
// once (so a change must fit in memory); the rest applies with the next deploy.
func (s *server) putService(w http.ResponseWriter, r *http.Request) {
	project, name := r.PathValue("p"), r.PathValue("s")
	if compile.Reserved(name) || compile.ReservedHost(name) {
		writeError(w, http.StatusBadRequest, "service names starting with pr<n>- or pr-<n> are kept for pull request previews")
		return
	}
	var raw map[string]json.RawMessage
	if !decode(w, r, &raw) {
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	snap, err := s.model.Snapshot(r.Context())
	if err != nil {
		s.fail(w, "snapshot", err)
		return
	}
	cfg := compile.Service{Name: name, Replicas: 1}
	cur, exists := findService(snap, project, name)
	if exists {
		cfg = *cur
		cfg.Stable, cfg.Candidate, cfg.Action, cfg.ActionRevision = nil, nil, "", 0
	}
	fields := map[string]any{"port": &cfg.Port, "replicas": &cfg.Replicas, "strategy": &cfg.Strategy, "policy": &cfg.Policy,
		"env": &cfg.Env, "memory_mb": &cfg.MemoryMB, "max_memory_mb": &cfg.MaxMemoryMB, "cpus": &cfg.CPUs, "health_path": &cfg.HealthPath,
		"release_command": &cfg.ReleaseCommand, "require_tests": &cfg.RequireTests, "volumes": &cfg.Volumes, "command": &cfg.Command,
		"networks": &cfg.Networks, "cron": &cfg.Cron, "http": &cfg.HTTP, "no_heal": &cfg.NoHeal, "slo": &cfg.SLO, "max_replicas": &cfg.MaxReplicas}
	if _, ok := raw["hosts"]; ok {
		writeError(w, http.StatusBadRequest, "custom domains are verified before they are routed: use `zyphron domains add "+project+" <host>`")
		return
	}
	// env adds to the service's variables; env_remove takes names away.
	if v, ok := raw["env_remove"]; ok {
		var names []string
		if err := json.Unmarshal(v, &names); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("env_remove: %v", err))
			return
		}
		cfg.Env = maps.Clone(cfg.Env)
		for _, n := range names {
			delete(cfg.Env, n)
		}
		delete(raw, "env_remove")
	}
	for k, v := range raw {
		dst, ok := fields[k]
		if !ok {
			writeError(w, http.StatusBadRequest, "unknown field "+strconv.Quote(k))
			return
		}
		// Lists and rules are replaced as a whole: decoding into the old ones would
		// keep what a new entry leaves out (read_only, timezone, timeout).
		switch k {
		case "http":
			cfg.HTTP = nil
		case "volumes":
			cfg.Volumes = nil
		case "cron":
			cfg.Cron = nil
		case "command":
			cfg.Command = nil
		case "release_command":
			cfg.ReleaseCommand = nil
		case "networks":
			cfg.Networks = nil
		}
		if err := json.Unmarshal(v, dst); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("%s: %v", k, err))
			return
		}
	}
	cfg.Replicas = max(cfg.Replicas, 1)
	if err := compile.CheckService(project, cfg); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := compile.CheckLinks(snap, cfg); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if exists && s.allocMB > 0 && (cur.Stable != nil || cur.Candidate != nil) &&
		(cfg.Copies() != cur.Copies() || cfg.MemoryMB != cur.MemoryMB) {
		next := cfg
		next.Stable, next.Candidate = cur.Stable, cur.Candidate
		trial := snap
		trial.Projects = slices.Clone(snap.Projects)
		for i := range trial.Projects {
			trial.Projects[i].Services = slices.Clone(trial.Projects[i].Services)
		}
		if t, ok := findService(trial, project, name); ok {
			*t = next
		}
		if err := compile.Fits(trial, s.allocMB, s.pub.base); err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
	}
	// The new configuration must compile into a valid plan, with a release in
	// progress so the release policy is checked too.
	err = s.pub.check(r.Context(), func(snap *compile.Snapshot) {
		next := cfg
		if cur, ok := findService(*snap, project, name); ok {
			next.Stable, next.Candidate = cur.Stable, cur.Candidate
		}
		if next.Candidate == nil {
			next.Candidate = &compile.Release{ID: "rcheck", Image: "check"}
		}
		if cur, ok := findService(*snap, project, name); ok {
			*cur = next
			return
		}
		for i := range snap.Projects {
			if snap.Projects[i].Name == project {
				snap.Projects[i].Services = append(snap.Projects[i].Services, next)
			}
		}
	})
	if err != nil {
		s.fail(w, "check service", err)
		return
	}
	if err := s.model.PutService(r.Context(), project, cfg); err != nil {
		s.fail(w, "put service", err)
		return
	}
	rev, err := s.pub.publish(r.Context(), nil)
	if err != nil {
		s.fail(w, "publish", err)
		return
	}
	s.audit(r, "service.put", map[string]any{"project": project, "service": name, "revision": rev})
	writeJSON(w, http.StatusOK, map[string]any{"project": project, "service": name, "revision": rev})
}

// release starts a release of image; it holds pub.mu.
// errInProgress: a release is in progress and the caller did not ask to replace it.
type errInProgress struct{ id string }

func (e errInProgress) Error() string {
	return fmt.Sprintf("release %s is in progress; wait for it, abort it, or deploy with replace", e.id)
}

// errNoRoom: the release does not fit in the memory the server may hand out.
type errNoRoom struct{ err error }

func (e errNoRoom) Error() string { return e.err.Error() }

// releaseReq asks for a release.
type releaseReq struct {
	project, service, image, strategy string

	replace  bool   // end a release in progress instead of refusing
	back     bool   // a rollback: nothing holds it back
	auto     bool   // by a pipeline
	override string // why it goes out although the error budget is spent
}

// startRelease makes image the service's candidate and publishes the plan.
// The caller holds s.pub.mu.
func (s *server) startRelease(ctx context.Context, req releaseReq) (string, int64, error) {
	project, name, image := req.project, req.service, req.image
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		return "", 0, err
	}
	svc, ok := findService(snap, project, name)
	if !ok {
		return "", 0, fmt.Errorf("service %s/%s: %w", project, name, compile.ErrNotFound)
	}
	if svc.Candidate != nil && !req.replace {
		return "", 0, errInProgress{svc.Candidate.ID}
	}
	if s.allocMB > 0 {
		if err := compile.Admit(snap, project, *svc, s.allocMB, s.pub.base); err != nil {
			return "", 0, errNoRoom{err}
		}
	}
	strategy, err := s.pace(ctx, project, *svc, req)
	if err != nil {
		return "", 0, err
	}
	// Enough visitors to tell a bad release by: a few of them meet it first.
	if strategy == "" && svc.Strategy == "" && !req.back && svc.PreviewPR == 0 && svc.Stable != nil && svc.Port != 0 && project != compile.SelfProject &&
		(plan.Service{Replicas: svc.Replicas}).EffectiveStrategy() == plan.StrategyBlueGreen && canJudge(s.knows(project+"-"+name), *svc, time.Now()) {
		strategy = plan.StrategyCanary
	}
	if err := s.pub.check(ctx, func(snap *compile.Snapshot) {
		if cur, ok := findService(*snap, project, name); ok {
			cur.Candidate, cur.Action = &compile.Release{ID: "rcheck", Image: image, Strategy: strategy}, ""
		}
	}); err != nil {
		return "", 0, err
	}
	id, err := s.model.CreateRelease(ctx, project, name, image, strategy)
	if err != nil {
		return "", 0, err
	}
	rev, err := s.pub.publish(ctx, nil)
	if err != nil {
		return id, 0, err
	}
	return id, rev, nil
}

func (s *server) release(w http.ResponseWriter, r *http.Request, req releaseReq, action string) {
	project, name, image := req.project, req.service, req.image
	id, rev, err := s.startRelease(r.Context(), req)
	var busy errInProgress
	var full errNoRoom
	switch {
	case errors.As(err, &busy):
		writeJSON(w, http.StatusConflict, map[string]string{"release": busy.id, "error": busy.Error()})
		return
	case isHeld(err):
		writeError(w, http.StatusConflict, err.Error())
		return
	case errors.As(err, &full):
		writeError(w, http.StatusUnprocessableEntity, full.Error())
		return
	case errors.Is(err, compile.ErrNotFound):
		writeError(w, http.StatusNotFound, fmt.Sprintf("service %s/%s not found", project, name))
		return
	case err != nil:
		s.fail(w, "release", err)
		return
	}
	s.audit(r, action, map[string]any{"project": project, "service": name, "release": id, "image": image, "revision": rev})
	writeJSON(w, http.StatusCreated, map[string]any{"release": id, "revision": rev})
}

// Releaser starts releases outside an HTTP request (pipelines), with the
// same checks as a deploy; a release in progress is replaced.
type Releaser struct{ s *server }

// CreateRelease releases image to project/service and publishes the plan.
func (r Releaser) CreateRelease(ctx context.Context, project, service, image, strategy string) (string, error) {
	r.s.pub.mu.Lock()
	defer r.s.pub.mu.Unlock()
	id, rev, err := r.s.startRelease(ctx, releaseReq{project: project, service: service, image: image, strategy: strategy, replace: true, auto: true})
	if err != nil {
		return "", err
	}
	if err := r.s.store.Audit(ctx, "pipeline", "release.deploy",
		map[string]any{"project": project, "service": service, "release": id, "image": image, "revision": rev}); err != nil {
		r.s.log.Error("audit", "err", err)
	}
	return id, nil
}

func (s *server) deploy(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Image    string `json:"image"`
		Strategy string `json:"strategy"`
		Replace  bool   `json:"replace"`
		Override string `json:"override"`
	}
	if !decode(w, r, &b) {
		return
	}
	if b.Image == "" {
		writeError(w, http.StatusBadRequest, "image is required")
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	s.release(w, r, releaseReq{project: r.PathValue("p"), service: r.PathValue("s"), image: b.Image, strategy: b.Strategy, replace: b.Replace,
		override: strings.TrimSpace(b.Override)}, "release.deploy")
}

// rollback redeploys a release that served before; a release in progress is replaced.
func (s *server) rollback(w http.ResponseWriter, r *http.Request) {
	project, name := r.PathValue("p"), r.PathValue("s")
	var b struct {
		Release string `json:"release"`
	}
	if !decode(w, r, &b) {
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	recs, err := s.model.Releases(r.Context(), project, name)
	if err != nil {
		s.fail(w, "releases", err)
		return
	}
	i := slices.IndexFunc(recs, func(x compile.ReleaseRecord) bool { return x.ID == b.Release && x.Status == "promoted" })
	if i < 0 {
		writeError(w, http.StatusNotFound, fmt.Sprintf("release %s never served %s/%s", b.Release, project, name))
		return
	}
	s.release(w, r, releaseReq{project: project, service: name, image: recs[i].Image, replace: true, back: true}, "release.rollback")
}

var actions = map[string]bool{plan.ActionPromote: true, plan.ActionPause: true, plan.ActionResume: true, plan.ActionAbort: true}

func (s *server) action(w http.ResponseWriter, r *http.Request) {
	project, name, act := r.PathValue("p"), r.PathValue("s"), r.PathValue("action")
	if !actions[act] {
		writeError(w, http.StatusNotFound, "unknown action "+act)
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	snap, err := s.model.Snapshot(r.Context())
	if err != nil {
		s.fail(w, "snapshot", err)
		return
	}
	svc, ok := findService(snap, project, name)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("service %s/%s not found", project, name))
		return
	}
	if svc.Candidate == nil {
		writeError(w, http.StatusConflict, fmt.Sprintf("no release of %s/%s is in progress", project, name))
		return
	}
	rev, err := s.model.SetAction(r.Context(), project, name, act)
	if err != nil {
		s.fail(w, "set action", err)
		return
	}
	planRev, err := s.pub.publish(r.Context(), nil)
	if err != nil {
		s.fail(w, "publish", err)
		return
	}
	s.audit(r, "release."+act, map[string]any{"project": project, "service": name, "release": svc.Candidate.ID, "revision": planRev})
	writeJSON(w, http.StatusOK, map[string]any{"release": svc.Candidate.ID, "action_revision": rev, "revision": planRev})
}

func (s *server) listReleases(w http.ResponseWriter, r *http.Request) {
	recs, err := s.model.Releases(r.Context(), r.PathValue("p"), r.PathValue("s"))
	if err != nil {
		s.fail(w, "releases", err)
		return
	}
	if recs == nil {
		recs = []compile.ReleaseRecord{}
	}
	writeJSON(w, http.StatusOK, recs)
}

func (s *server) listEvents(w http.ResponseWriter, r *http.Request) {
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if r.URL.Query().Get("after") == "" {
		after, err = 0, nil
	}
	if err != nil || after < 0 {
		writeError(w, http.StatusBadRequest, "after must be a non-negative cursor")
		return
	}
	evs, err := s.model.EventsAfter(r.Context(), after, 500)
	if err != nil {
		s.fail(w, "events", err)
		return
	}
	if evs == nil {
		evs = []compile.StoredEvent{}
	}
	writeJSON(w, http.StatusOK, evs)
}

// DomainAdded says when a custom domain waits for its first check.
func (r Releaser) DomainAdded() <-chan struct{} { return r.s.domainAdded }

// KeepPublished publishes again, until ctx ends, what could not be published
// when it was saved: a release would otherwise wait for the next change.
func (r Releaser) KeepPublished(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !r.s.pub.behind.Load() {
			continue
		}
		if err := r.Refresh(ctx); err != nil {
			r.s.log.Error("publish the plan again", "err", err)
			continue
		}
		r.s.log.Info("published the plan that could not be published before")
	}
}

// Refresh publishes the plan again if this server compiles another one than the
// latest: after an update, or a change of the install's settings.
func (r Releaser) Refresh(ctx context.Context) (err error) {
	r.s.pub.mu.Lock()
	defer r.s.pub.mu.Unlock()
	defer func() { r.s.pub.settle(err) }()
	p, _, err := r.s.pub.build(ctx, nil, nil)
	if err != nil {
		return err
	}
	rev, err := r.s.store.LatestRevision(ctx)
	if err != nil {
		return err
	}
	if rev > 0 {
		latest, err := r.s.model.LatestPlan(ctx)
		if err != nil {
			return err
		}
		latest.Revision = 0
		was, err := json.Marshal(latest)
		if err != nil {
			return err
		}
		is, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if bytes.Equal(was, is) {
			return nil
		}
	}
	_, err = r.s.pub.publish(ctx, nil)
	return err
}

// Republish recompiles the plan from the model, for changes made outside the
// API (a custom domain verified or unrouted by its DNS checks).
func (r Releaser) Republish(ctx context.Context) error {
	r.s.pub.mu.Lock()
	defer r.s.pub.mu.Unlock()
	_, err := r.s.pub.publish(ctx, nil)
	return err
}
