// Package api is the server's HTTP API, used by the agent, the CLI and
// the dashboard.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
)

// Store is what the API needs from the database.
type Store interface {
	CheckToken(ctx context.Context, plain, kind string) (bool, error)
	PutPlan(ctx context.Context, p plan.Plan) (int64, error)
	WaitForPlanAfter(ctx context.Context, rev int64) (plan.Plan, bool, error)
	LatestRevision(ctx context.Context) (int64, error)
	RecordEvents(ctx context.Context, evs []release.Event) ([]release.Event, error)
	AdvanceRevisions(ctx context.Context, past int64) error
	RecordAgentStatus(ctx context.Context, s plan.Status) error
	Audit(ctx context.Context, actor, action string, detail any) error
}

const maxBody = 1 << 20

// New returns the API handler without the project model (plans only).
func New(store Store, log *slog.Logger) http.Handler { return NewWith(Config{Store: store, Log: log}) }

// NewWith returns the API handler.
func NewWith(cfg Config) http.Handler {
	h, _ := NewServer(cfg)
	return h
}

// NewServer returns the API handler and a Releaser for pipelines (usable
// when cfg.Model is set).
func NewServer(cfg Config) (http.Handler, Releaser) {
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &server{store: cfg.Store, log: log, model: cfg.Model, allocMB: cfg.AllocatableMB, notifier: cfg.Notifier, after: cfg.AfterPromotion,
		pub: &publisher{store: cfg.Store, model: cfg.Model, base: cfg.Base, dns: cfg.DNS}, done: cfg.Done, previewGoneHook: cfg.PreviewGone, dns: cfg.DNS, asks: newAsks(), domainAdded: make(chan struct{}, 1)}
	mux := http.NewServeMux()
	if s.model != nil {
		mux.Handle("POST /v1/projects", s.auth("owner", s.createProject))
		mux.Handle("PUT /v1/projects/{p}/address", s.auth("owner", s.setAddress))
		mux.Handle("GET /v1/addresses", s.auth("owner", s.suggestAddress))
		mux.Handle("GET /v1/cloudflare", s.auth("owner", s.cloudflareStatus))
		mux.Handle("PUT /v1/cloudflare", s.auth("owner", s.connectCloudflare))
		mux.Handle("DELETE /v1/cloudflare", s.auth("owner", s.disconnectCloudflare))
		mux.Handle("GET /v1/agent/dns", s.auth("agent", s.agentDNS))
		mux.Handle("DELETE /v1/projects/{p}", s.auth("owner", s.deleteProject))
		mux.Handle("PUT /v1/projects/{p}/services/{s}", s.auth("owner", s.putService))
		mux.Handle("DELETE /v1/projects/{p}/services/{s}", s.auth("owner", s.deleteService))
		mux.Handle("POST /v1/projects/{p}/services/{s}/deploy", s.auth("owner", s.deploy))
		mux.Handle("POST /v1/projects/{p}/services/{s}/rollback", s.auth("owner", s.rollback))
		mux.Handle("POST /v1/projects/{p}/services/{s}/{action}", s.auth("owner", s.action))
		mux.Handle("GET /v1/projects/{p}/services/{s}/releases", s.auth("owner", s.listReleases))
		mux.Handle("GET /v1/events", s.auth("owner", s.listEvents))
		mux.Handle("POST /v1/agent/resources", s.auth("agent", s.raiseMemory))
		if cfg.Ops != nil {
			s.ops = cfg.Ops
			mux.Handle("POST /v1/agent/metrics", s.auth("agent", s.putMetrics))
			mux.Handle("GET /v1/metrics", s.auth("owner", s.metrics))
			mux.Handle("GET /v1/usage", s.auth("owner", s.usage))
			mux.Handle("GET /v1/agent/asks", s.auth("agent", s.nextAsk))
			mux.Handle("POST /v1/agent/asks/{id}", s.auth("agent", s.putAnswer))
			mux.Handle("GET /v1/containers", s.auth("owner", s.containers))
			mux.Handle("GET /v1/logs", s.auth("owner", s.logs))
			mux.Handle("GET /v1/server/reboot", s.auth("owner", s.reboot))
			mux.Handle("POST /v1/server/reboot", s.auth("owner", s.reboot))
			mux.Handle("DELETE /v1/server/reboot", s.auth("owner", s.reboot))
			if cfg.Monitoring != nil {
				s.mountMonitoring(mux, cfg.Monitoring)
			}
			if cfg.Explain != nil {
				s.mountExplain(mux, cfg.Explain)
			}
			mux.Handle("GET /v1/update", s.auth("owner", s.updateStatus))
			mux.Handle("PUT /v1/update", s.auth("owner", s.setUpdates))
			mux.Handle("POST /v1/update", s.auth("owner", s.startUpdate))
			mux.Handle("DELETE /v1/update", s.auth("owner", s.cancelUpdate))
			mux.Handle("GET /v1/server/disk", s.auth("owner", s.disk))
			mux.Handle("POST /v1/server/disk/clean", s.auth("owner", s.disk))
			mux.Handle("GET /v1/drill", s.auth("owner", s.drill))
			mux.Handle("DELETE /v1/drill", s.auth("owner", s.drill))
			mux.Handle("POST /v1/projects/{p}/services/{s}/drill", s.auth("owner", s.drill))
			mux.Handle("GET /v1/backups", s.auth("owner", s.backups))
			mux.Handle("POST /v1/backups", s.auth("owner", s.startBackup))
			mux.Handle("GET /v1/status", s.auth("owner", s.status))
			mux.Handle("GET /v1/incidents", s.auth("owner", s.incidents))
			mux.Handle("GET /v1/report", s.auth("owner", s.report))
			mux.Handle("GET /v1/slo", s.auth("owner", s.slo))
			mux.Handle("GET /v1/learned", s.auth("owner", s.listLearned))
			mux.Handle("POST /v1/projects/{p}/services/{s}/forget", s.auth("owner", s.forget))
		}
		if cfg.Adopted != nil {
			s.adopted = cfg.Adopted
			mux.Handle("POST /v1/projects/{p}/adopted", s.auth("owner", s.adopt))
			mux.Handle("GET /v1/projects/{p}/adopted", s.auth("owner", s.listAdopted))
			mux.Handle("GET /v1/existing", s.auth("owner", s.listExisting))
			mux.Handle("GET /v1/existing/{app}", s.auth("owner", s.proposeImport))
			mux.Handle("POST /v1/existing/{app}", s.auth("owner", s.importApp))
			mux.Handle("POST /v1/containers/{name}/stop", s.auth("owner", s.powerContainer(false)))
			mux.Handle("POST /v1/containers/{name}/start", s.auth("owner", s.powerContainer(true)))
			mux.Handle("DELETE /v1/projects/{p}/adopted/{name}", s.auth("owner", s.forgetAdopted))
		}
		if cfg.Domains != nil {
			s.domains = cfg.Domains
			mux.Handle("POST /v1/projects/{p}/domains", s.auth("owner", s.addDomain))
			mux.Handle("GET /v1/projects/{p}/domains", s.auth("owner", s.listDomains))
			mux.Handle("DELETE /v1/projects/{p}/domains/{host}", s.auth("owner", s.removeDomain))
			mux.Handle("PUT /v1/projects/{p}/cloudflare", s.auth("owner", s.setCloudflare))
			mux.Handle("PUT /v1/projects/{p}/status-page", s.auth("owner", s.setStatusPage))
		}
	}
	if cfg.Jobs != nil {
		s.jobs = cfg.Jobs
		mux.Handle("GET /v1/agent/jobs", s.auth("agent", s.claimJob))
		mux.Handle("POST /v1/agent/jobs/{id}/logs", s.auth("agent", s.jobLogs))
		mux.Handle("POST /v1/agent/jobs/{id}/result", s.auth("agent", s.jobResult))
		mux.Handle("POST /v1/jobs/{id}/cancel", s.auth("owner", s.cancelJob))
	}
	if cfg.Runs != nil && cfg.RunStore != nil {
		s.runs, s.runStore = cfg.Runs, cfg.RunStore
		mux.Handle("POST /v1/projects/{p}/services/{s}/runs", s.auth("owner", s.startRun))
		mux.Handle("GET /v1/runs", s.auth("owner", s.listRuns))
		mux.Handle("GET /v1/runs/{id}", s.auth("owner", s.getRun))
		mux.Handle("GET /v1/runs/{id}/logs", s.auth("owner", s.runLogs))
		mux.Handle("POST /v1/runs/{id}/cancel", s.auth("owner", s.cancelRun))
		mux.Handle("POST /v1/apps", s.auth("owner", s.createApp))
	}
	if cfg.GitHub != nil {
		s.mountGitHub(mux, cfg.GitHub)
	}
	if cfg.Email != nil {
		s.mountEmail(mux, cfg.Email)
	}
	if ts, ok := cfg.Store.(TokenStore); ok {
		s.mountTokens(mux, ts)
	}
	if ws, ok := cfg.Store.(WatchStore); ok {
		s.mountWatch(mux, ws)
	}
	// /healthz includes a database ping: a server that cannot reach Postgres is
	// not healthy, and the self-deploy keeper relies on that.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if _, err := s.store.LatestRevision(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "db": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "db": "ok"})
	})
	mux.Handle("GET /v1/version", s.auth("agent", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"version": version.Version, "commit": version.Commit})
	}))
	// The self-deploy keeper's check that this server knows the agent's token.
	mux.Handle("GET /v1/whoami", s.auth("agent", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"kind": "agent"})
	}))
	mux.Handle("GET /v1/agent/busy", s.auth("agent", s.busy))
	mux.Handle("GET /v1/agent/plan", s.auth("agent", s.getPlan))
	mux.Handle("POST /v1/agent/status", s.auth("agent", s.postStatus))
	mux.Handle("POST /v1/agent/events", s.auth("agent", s.postEvents))
	mux.Handle("PUT /v1/plan", s.auth("owner", s.putPlan))
	s.self = mux
	return mux, Releaser{s: s}
}

type server struct {
	store           Store
	log             *slog.Logger
	model           Model
	allocMB         int
	notifier        Notifier
	pub             *publisher
	jobs            JobStore
	runs            Runner
	runStore        RunStore
	github          *GitHubConfig
	previewGoneHook func(ctx context.Context, project, service string)
	domains         DomainStore
	ops             OpsStore
	adopted         AdoptStore
	dns             *dnsconn.Conn
	asks            *asks
	recMu           sync.Mutex
	recMade         map[string]bool // names behind Cloudflare whose record is right

	domainAdded chan struct{} // a custom domain waits for its first check
	done        <-chan struct{}
	self        http.Handler // this API, for a request made of several
	states      *setupStates
	after       func(context.Context) // after a promotion (retention)
	afterMu     sync.Mutex
	learned     atomic.Pointer[map[string]ops.Learned] // by service, renewed every hour
}

type ownerKey struct{}

// AsOwner marks a request as the owner's, already authenticated: the dashboard
// calls the API in-process after checking its session.
func AsOwner(ctx context.Context) context.Context { return context.WithValue(ctx, ownerKey{}, true) }

func (s *server) auth(kind string, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if kind == "owner" && r.Context().Value(ownerKey{}) != nil {
			next(w, r)
			return
		}
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		valid, err := s.store.CheckToken(r.Context(), tok, kind)
		if err != nil {
			s.log.Error("check token", "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if !valid {
			writeError(w, http.StatusUnauthorized, "invalid token")
			return
		}
		next(w, r)
	})
}

func (s *server) getPlan(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, err := strconv.ParseInt(q.Get("after"), 10, 64)
	if err != nil || after < 0 {
		writeError(w, http.StatusBadRequest, "after must be a non-negative revision")
		return
	}
	wait := 30
	if v := q.Get("wait"); v != "" {
		if wait, err = strconv.Atoi(v); err != nil || wait < 0 || wait > 60 {
			writeError(w, http.StatusBadRequest, "wait must be 0..60 seconds")
			return
		}
	}
	if after > 0 {
		latest, err := s.store.LatestRevision(r.Context())
		if err != nil {
			s.log.Error("latest revision", "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if after > latest {
			// The agent has a plan this server never stored: the database was reset
			// or restored. Make the next plan land above the agent's revision.
			s.log.Warn("agent is ahead of the server; advancing revisions", "agent_revision", after, "server_revision", latest)
			if err := s.store.AdvanceRevisions(r.Context(), after); err != nil {
				s.log.Error("advance revisions", "err", err)
			}
			writeError(w, http.StatusConflict, fmt.Sprintf(
				"agent holds revision %d but the server's newest is %d; the next plan stored will be above %d", after, latest, after))
			return
		}
	}
	ctx, cancel := s.longPoll(r, wait)
	defer cancel()
	p, ok, err := s.store.WaitForPlanAfter(ctx, after)
	if err != nil {
		s.log.Error("wait for plan", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// postEvents stores release events from the agent. Duplicate ids are ignored,
// so the agent can retry a delivery whose reply it never saw.
func (s *server) postEvents(w http.ResponseWriter, r *http.Request) {
	var evs []release.Event
	if !decode(w, r, &evs) {
		return
	}
	for _, e := range evs {
		if e.ID == "" || e.Service == "" || e.Kind == "" {
			writeError(w, http.StatusBadRequest, "every event needs id, service and kind")
			return
		}
	}
	fresh, err := s.store.RecordEvents(r.Context(), evs)
	if err != nil {
		s.log.Error("record events", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if s.notifier != nil {
		s.notifier.Notify(fresh) // only events seen for the first time: a retry emails nothing
	}
	if s.after != nil && slices.ContainsFunc(fresh, func(e release.Event) bool { return e.Kind == release.KindPromoted }) {
		go func() {
			s.afterMu.Lock()
			defer s.afterMu.Unlock()
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
			defer cancel()
			s.after(ctx)
		}()
	}
	// A finished release changes stable and candidate: recompile the plan.
	if s.model != nil && slices.ContainsFunc(evs, func(e release.Event) bool {
		return e.Kind == release.KindPromoted || e.Kind == release.KindRolledBack || e.Kind == release.KindFailed
	}) {
		s.pub.mu.Lock()
		_, err := s.pub.publish(r.Context(), nil)
		s.pub.mu.Unlock()
		if err != nil {
			s.log.Error("publish after release finished", "err", err)
			// The events are stored; a 500 makes the agent redeliver them, and the
			// redelivery (not new, but still finishing a release) publishes again.
			// An invalid plan would fail every time and hold up the agent's queue.
			if !errors.Is(err, compile.ErrInvalid) {
				writeError(w, http.StatusInternalServerError, "internal error")
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) postStatus(w http.ResponseWriter, r *http.Request) {
	var st plan.Status
	if !decode(w, r, &st) {
		return
	}
	if err := s.store.RecordAgentStatus(r.Context(), st); err != nil {
		s.log.Error("record status", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err := s.recordAdopted(r.Context(), st.Adopted); err != nil {
		// The next report (every pass) records it again.
		s.log.Error("record adopted containers", "err", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) putPlan(w http.ResponseWriter, r *http.Request) {
	var p plan.Plan
	if !decode(w, r, &p) {
		return
	}
	p.Revision = 0
	if s.model != nil {
		snap, err := s.model.Snapshot(r.Context())
		if err != nil {
			s.fail(w, "snapshot", err)
			return
		}
		if id, host := namesService(p, snap); id != "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("the route of %s names %s, a service Zyphron deploys. Its routes are not written by hand: give the service the domain (zyphron domains add), and send paths to other containers with its path rules", host, id))
			return
		}
	}
	if len(p.Services) > 0 {
		writeError(w, http.StatusBadRequest, "services are not written by hand: create them with /v1/projects and deploy them")
		return
	}
	if len(p.Adopted) > 0 {
		writeError(w, http.StatusBadRequest, "adopted containers are not written by hand: adopt them with /v1/projects/{p}/adopted")
		return
	}
	// With a model the merged plan is validated (routes may name adopted
	// containers, which only the model holds); without one, this plan alone.
	if s.model == nil {
		if err := p.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var rev int64
	var err error
	if s.model != nil {
		// Keep the deployed services next to the owner's containers.
		s.pub.mu.Lock()
		rev, err = s.pub.publish(r.Context(), &p)
		s.pub.mu.Unlock()
		if errors.Is(err, compile.ErrInvalid) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		rev, err = s.store.PutPlan(r.Context(), p)
	}
	if err != nil {
		s.log.Error("put plan", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err := s.store.Audit(r.Context(), "owner", "plan.put", map[string]int64{"revision": rev}); err != nil {
		s.log.Error("audit", "err", err)
	}
	writeJSON(w, http.StatusCreated, map[string]int64{"revision": rev})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "body larger than 1 MiB")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// namesService finds a hand-written route to a deployed service: the next publish
// would take it for the service's own and drop it.
func namesService(p plan.Plan, snap compile.Snapshot) (id, host string) {
	deployed := map[string]bool{}
	for _, pr := range snap.Projects {
		for _, s := range pr.Services {
			deployed[pr.Name+"-"+s.Name] = true
		}
	}
	for _, r := range p.Routes {
		for _, u := range r.Upstreams {
			if deployed[u.Service] {
				return u.Service, strings.Join(r.Hosts, ", ")
			}
		}
	}
	return "", ""
}
