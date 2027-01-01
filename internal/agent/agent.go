package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/observe"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/usage"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/backup"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// ProxyApplier pushes routes to the edge proxy (proxy.Applier satisfies it).
type ProxyApplier interface {
	Apply(ctx context.Context, routes []plan.Route) error
}

// wildcarder is a ProxyApplier that can serve a wildcard certificate.
type wildcarder interface{ SetWildcard(w *proxy.Wildcard) }

// Config configures the agent loop. Zero durations take the defaults.
type Config struct {
	Headroom  func() int // host memory free for raises, in MB (nil: as the host says)
	ServerURL string
	Token     string // agent token; if empty it is read from TokenFile on every request
	TokenFile string // may not exist yet: until it does, only system components are enforced
	StatePath string
	Interval  time.Duration // how often to reconcile even without a new plan (default 15s)
	LongPoll  time.Duration // how long one plan request may wait (default 30s)
	RetryMin  time.Duration // first backoff after a server error (default 1s)
	RetryMax  time.Duration // backoff ceiling (default 30s)
	Runtime   runtime.Runtime
	Proxy     ProxyApplier // optional
	// DNS keeps the provider of the wildcard certificate. Nil: one certificate
	// per name.
	DNS       *dnsconf.Keeper
	Edge      string    // Caddy's component or container name (default DefaultEdge): it joins every project network
	System    plan.Plan // bootstrap components (LoadSystem), enforced even without a server plan
	Reconcile Options   // zero value means DefaultOptions
	Logger    *slog.Logger

	// Releases of plan services.
	AccessLog string              // Caddy access log file to tail for release analysis
	Metrics   release.StatsSource // overrides the access-log window (tests)
	Jobs      release.JobRunner   // runs release commands and server jobs (nil: no server jobs)
	Probe     release.Prober      // HTTP readiness probes (through Caddy)
	// Mail, when set, emails an event now; the agent uses it for the self-deploy
	// keeper's failures, which the server (perhaps the broken one) may never send.
	Mail        func(ctx context.Context, e release.Event) error
	ReleaseDir  string        // release state (default: <state dir>/releases)
	EventsDir   string        // undelivered events (default: <state dir>/events)
	ReleaseTick time.Duration // how often releases advance (default Interval/5, at least 1s)
	// ProxyRecheck is how often unchanged routes are applied again (default
	// 1 minute): Caddy ignores an identical config, and one that lost its
	// config (a lost volume) gets it back.
	ProxyRecheck time.Duration
	// Host checks, every HostTick (default 30 s): pressure events and the
	// optional ballast. Both nil: none.
	Pressure *resources.Pressure
	Ballast  *resources.Ballast
	HostTick time.Duration
	// Usage records what the host and every container use, a point a minute; its
	// List is set by Run. Nil: no history.
	Usage *usage.Recorder
	// Backups, when set, runs the scheduled backups (its Put is set by Run).
	Backups *backup.Scheduler
	// Care restarts live copies that stop answering and reports what it cannot
	// fix; its runtime, probe, stats and state file are set by Run. Nil: off.
	Care *Caretaker
	// Email follows the email settings made in the dashboard. Nil: Mail is set
	// up on the host.
	Email *mailconf.Keeper
	// Reboot restarts the machine when the owner planned it. Nil: never.
	Reboot *Rebooter
	// Presence notices that the whole machine was off. Nil: nobody does.
	Presence *Presence
	// Drills try live services out when the owner asks. Nil: never.
	Drills *Drills
	// Updates keeps Zyphron itself up to date. Nil: never.
	Updates *Updates
	// Clean removes old images this agent pulled. Nil: off.
	Clean *Cleaner
	// Monitor runs the optional monitoring programs. Nil: never.
	Monitor *observe.Monitor
	// Certs checks the certificates Caddy serves for the plan's hosts, a
	// minute after start and then daily. Nil: no check.
	Certs *CertChecker
	// Door lets Caddy reach the server, for the dashboard's address. Nil: that
	// address is not served.
	Door *Door

	// Server jobs (pipeline tests).
	JobDir        string        // scratch copies of checkouts (default: <state dir>/jobs)
	JobSourceRoot string        // checkouts a job may copy must be under it ("" refuses them)
	JobHeartbeat  time.Duration // how often job output is sent (default 2s)
}

func (c *Config) defaults() {
	if c.Interval == 0 {
		c.Interval = 15 * time.Second
	}
	if c.LongPoll == 0 {
		c.LongPoll = 30 * time.Second
	}
	if c.RetryMin == 0 {
		c.RetryMin = time.Second
	}
	if c.RetryMax == 0 {
		c.RetryMax = 30 * time.Second
	}
	if c.Reconcile == (Options{}) {
		c.Reconcile = DefaultOptions
	}
	if c.Edge == "" {
		c.Edge = DefaultEdge
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.ReleaseDir == "" {
		c.ReleaseDir = filepath.Join(filepath.Dir(c.StatePath), "releases")
	}
	if c.EventsDir == "" {
		c.EventsDir = filepath.Join(filepath.Dir(c.StatePath), "events")
	}
	if c.JobDir == "" {
		c.JobDir = filepath.Join(filepath.Dir(c.StatePath), "jobs")
	}
	if c.JobHeartbeat == 0 {
		c.JobHeartbeat = 2 * time.Second
	}
	if c.HostTick == 0 {
		c.HostTick = 30 * time.Second
	}
	if c.ProxyRecheck == 0 {
		c.ProxyRecheck = time.Minute
	}
	if c.ReleaseTick == 0 {
		c.ReleaseTick = max(c.Interval/5, time.Second)
	}
}

// Run enforces the last known plan every Interval and applies newer valid plans
// from the server. It keeps enforcing the stored plan while the server is
// unreachable, and returns when ctx ends.
func Run(ctx context.Context, cfg Config) error {
	cfg.defaults()
	log := cfg.Logger
	store := Store{Path: cfg.StatePath}
	// Before any plan is stored: backups name this directory, and a path that
	// is missing fails them.
	if err := os.MkdirAll(filepath.Dir(cfg.StatePath), 0o700); err != nil {
		log.Error("create the agent's directory", "err", err)
	}
	client := func() (Client, bool) {
		tok := cfg.Token
		if tok == "" && cfg.TokenFile != "" {
			b, err := os.ReadFile(cfg.TokenFile)
			if err != nil {
				return Client{}, false
			}
			tok = strings.TrimSpace(string(b))
		}
		return Client{BaseURL: cfg.ServerURL, Token: tok}, tok != ""
	}

	current, have, err := store.Load()
	if err != nil {
		log.Error("stored plan unusable; waiting for the server", "err", err)
	}
	var lastRev atomic.Int64
	polled := &pollRecord{}
	if have {
		polled.often.Store(releasesSelf(current))
		lastRev.Store(current.Revision)
	}

	incoming := make(chan plan.Plan, 1)
	if cfg.Email != nil {
		go followEmail(ctx, cfg.Email, client, emailEvery, log)
	}
	go fetchLoop(ctx, cfg, client, &lastRev, polled, incoming)

	rec := NewReconciler(cfg.Runtime, cfg.Reconcile)
	if cfg.Usage != nil {
		cfg.Usage.List = cfg.Runtime.List
		q := &usage.Queue{Dir: filepath.Join(filepath.Dir(cfg.StatePath), "metrics")}
		uctx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			cfg.Usage.Run(uctx, func(ps []plan.MetricPoint) error {
				if cfg.Monitor != nil && cfg.Monitor.Running() {
					go func() {
						if err := observe.SendMetrics(ctx, observe.MetricsURL, ps); err != nil && ctx.Err() == nil {
							log.Debug("metrics not copied to the monitoring", "err", err)
						}
					}()
				}
				return q.Put(ps)
			}, log)
		}()
		defer func() { // the minute it is in goes to disk before the agent ends
			stop()
			<-done
		}()
		go deliverMetrics(ctx, client, q, log)
	}
	if cfg.Monitor != nil {
		cfg.Monitor.Password = func(ctx context.Context) (string, error) {
			c, ok := client()
			if !ok {
				return "", errors.New("no agent token yet")
			}
			return c.fetchMonitoring(ctx)
		}
		if f, ok := cfg.Runtime.(observe.Follower); ok {
			ship := &observe.Shipper{RT: f, List: cfg.Runtime.List, On: cfg.Monitor.Running, URL: observe.LogsURL,
				Path: filepath.Join(filepath.Dir(cfg.StatePath), "logs-sent.json"), Log: log}
			go ship.Run(ctx)
		}
	}
	stats := cfg.Metrics
	if stats == nil {
		w := metrics.NewWindow(time.Hour)
		stats = w
		if cfg.AccessLog != "" {
			go tailInto(ctx, cfg.AccessLog, func(s metrics.Sample) {
				w.Add(s)
				if cfg.Usage != nil {
					cfg.Usage.Request(s)
				}
			}, log)
		}
	}
	machine := &release.Machine{RT: cfg.Runtime, Jobs: cfg.Jobs, Metrics: stats, Probe: cfg.Probe, Now: time.Now, StateDir: cfg.ReleaseDir,
		Keeper: &release.Keeper{PolledBy: polled.by, Whoami: whoami(cfg.Probe, client)}}
	queue := &EventQueue{Dir: cfg.EventsDir}
	self := map[string]bool{}   // services of Zyphron's own server, in the current plan
	var emailed []release.Event // while the queue takes nothing, the machine offers the same events again
	machine.Outbox = func(evs []release.Event) error {
		again := func(e release.Event) int {
			return slices.IndexFunc(emailed, func(x release.Event) bool { return x.ID == e.ID })
		}
		evs = slices.Clone(evs)
		for i, e := range evs {
			if j := again(e); j >= 0 {
				evs[i] = emailed[j]
				continue
			}
			log.Info("release event", "service", e.Service, "release", e.Release, "kind", e.Kind, "message", e.Message)
			evs[i] = emailSelf(ctx, []release.Event{e}, self, cfg.Mail)[0]
			emailed = append(emailed, evs[i])
		}
		if err := queue.Put(evs); err != nil {
			return err
		}
		emailed = slices.DeleteFunc(emailed, func(x release.Event) bool {
			return slices.ContainsFunc(evs, func(e release.Event) bool { return e.ID == x.ID })
		})
		return nil
	}
	go deliverLoop(ctx, cfg, client, queue)
	if cfg.Backups != nil {
		// Emailed from here first: the server cannot report that its own
		// database is down.
		cfg.Backups.Put = func(evs []release.Event) error {
			return queue.Put(emailNow(ctx, evs, cfg.Mail, func(release.Event) bool { return true }))
		}
		backupsDone := make(chan struct{})
		defer func() { <-backupsDone }() // a stopped backup removes its partial snapshot
		go func() { defer close(backupsDone); cfg.Backups.Loop(ctx) }()
	}
	if cfg.Jobs != nil {
		w := &jobWorker{RT: cfg.Runtime, Jobs: cfg.Jobs, Client: client, Dir: cfg.JobDir, SourceRoot: cfg.JobSourceRoot,
			LongPoll: cfg.LongPoll, Heartbeat: cfg.JobHeartbeat, RetryMin: cfg.RetryMin, RetryMax: cfg.RetryMax, Log: log}
		go w.Loop(ctx)
	}
	weights := map[string]map[string]int{} // service id -> release id -> weight, from the last release tick
	if have {
		// Route as before the restart until the first release tick.
		for _, s := range current.Services {
			if w, err := machine.Weights(s.ID()); err != nil {
				log.Error("release state", "service", s.ID(), "err", err)
			} else if len(w) > 0 {
				weights[s.ID()] = w
			}
		}
	}

	var routesApplied [32]byte
	var appliedAt time.Time
	proxyOK := false
	dns := &dnsSync{keeper: cfg.DNS, client: client, log: log}
	if w, ok := cfg.Proxy.(wildcarder); ok {
		dns.proxy = w
	}
	warm := &warming{rt: cfg.Runtime, probe: cfg.Probe}
	applyProxy := func(ctx context.Context) error {
		if cfg.Proxy == nil || !have { // no server plan yet: leave Caddy's config alone
			return nil
		}
		// Before any route needs it. A network Caddy cannot join must not hold
		// up the other projects' routes: its own new version fails its probe
		// (which goes through Caddy) and never gets traffic.
		if err := connectEdge(ctx, cfg.Runtime, cfg.Edge, current.ProjectNetworks); err != nil {
			log.Error("connect Caddy to project networks", "err", err)
		}
		routes, err := effectiveRoutes(ctx, cfg.Runtime, current, weights, warm)
		if err != nil {
			return err
		}
		if m := current.Monitoring; m != nil && m.Host != "" && cfg.Monitor != nil && cfg.Monitor.Running() {
			routes = append(slices.Clone(routes), plan.Route{Hosts: []string{m.Host}, Upstreams: []plan.Upstream{{Service: observe.Grafana, Port: observe.GrafanaPort, Weight: 1}}})
		}
		if d := current.Dashboard; d != nil && cfg.Door != nil {
			if err := cfg.Door.Open(ctx, cfg.ServerURL); err != nil {
				log.Error("the dashboard is not reachable at its address", "host", d.Host, "err", err)
			} else {
				routes = append(slices.Clone(routes), dashboardRoute(*d))
			}
		}
		h := routesHash(routes)
		if dns.sync(ctx, current.DNS) {
			proxyOK = false
		}
		if proxyOK && h == routesApplied && time.Since(appliedAt) < cfg.ProxyRecheck {
			return nil
		}
		if err := dns.apply(func() error { return cfg.Proxy.Apply(ctx, routes) }); err != nil {
			proxyOK = false
			return err
		}
		proxyOK, routesApplied, appliedAt = true, h, time.Now()
		return nil
	}
	tickReleases := func() {
		if !have {
			return
		}
		inPlan := map[string]bool{}
		clear(self)
		for _, s := range current.Services {
			if s.SelfDeploy {
				self[s.ID()] = true
			}
		}
		for _, s := range current.Services {
			inPlan[s.ID()] = true
			w, _, err := machine.Step(ctx, s) // events go through machine.Outbox
			if err != nil {
				log.Error("release", "service", s.ID(), "err", err)
			}
			if w != nil {
				weights[s.ID()] = w
			}
		}
		for id := range weights {
			if !inPlan[id] {
				delete(weights, id)
			}
		}
		if err := removeOrphanVersions(ctx, cfg.Runtime, inPlan); err != nil {
			log.Error("remove versions of removed services", "err", err)
		} else if err := machine.Forget(inPlan); err != nil {
			log.Error("forget removed services", "err", err)
		}
		if err := applyProxy(ctx); err != nil {
			log.Error("proxy", "err", err)
		}
	}
	adopt := &adoptState{}
	adoptPath := filepath.Join(filepath.Dir(cfg.StatePath), "adopted.json")
	if err := loadJSON(adoptPath, adopt); err != nil {
		log.Error("what was reported about adopted containers is unreadable; starting afresh", "err", err)
		adopt = &adoptState{}
	}
	var adoptedSeen map[string]plan.ObservedAdopted
	followAdopted := func() {
		if ad, ok := cfg.Runtime.(runtime.Adopter); ok && have {
			var evs []release.Event
			evs, adoptedSeen = adopt.pass(ctx, cfg.Runtime, ad, current.Adopted)
			for _, e := range evs {
				log.Warn("adopted container", "kind", e.Kind, "message", e.Message)
			}
			if err := queue.Put(evs); err != nil {
				log.Error("queue events", "err", err)
			}
			if err := saveJSON(adoptPath, adopt); err != nil {
				log.Error("save what was reported about adopted containers", "err", err)
			}
		}
	}
	apply := func() {
		followAdopted() // first: a route to one needs it on Caddy's network
		effective, conflicts := MergeSystem(cfg.System, current)
		// Without a server plan only system components are touched, so an empty,
		// missing or unreadable state file never removes apps.
		var keep []string
		if cfg.Monitor != nil && have {
			var evs []release.Event
			var parts []plan.Container
			parts, keep, evs = cfg.Monitor.Sync(ctx, current.Monitoring, cfg.Pressure != nil && cfg.Pressure.DiskFilling())
			effective.Containers = append(effective.Containers, parts...)
			for _, e := range evs {
				log.Info("monitoring", "kind", e.Kind, "message", e.Message)
			}
			if err := queue.Put(evs); err != nil {
				log.Error("queue events", "err", err)
			}
		}
		res := rec.Pass(ctx, effective, PassOptions{SystemOnly: !have, BeforeRetire: applyProxy, Keep: keep,
			Join: map[string][]string{cfg.Edge: current.ProjectNetworks, observe.Collector: current.ProjectNetworks}})
		for k, e := range conflicts {
			res.Errors[k] = e
		}
		if _, failed := res.Errors["proxy"]; !failed {
			if err := applyProxy(ctx); err != nil {
				res.Errors["proxy"] = err
			} else if have {
				full := effective
				full.Services, full.Adopted = current.Services, current.Adopted
				if err := pruneNetworks(ctx, cfg.Runtime, cfg.Edge, full); err != nil {
					log.Warn("remove unused networks", "err", err)
				}
			}
		}
		if dns.err != nil {
			res.Errors["dns"] = dns.err
		}
		st := plan.Status{Revision: current.Revision, Started: res.Started, Replaced: res.Replaced,
			Removed: res.Removed, ObservedAt: time.Now().UTC(), Adopted: adoptedSeen}
		if cfg.Pressure != nil {
			st.Host = cfg.Pressure.Read()
		}
		if cfg.Monitor != nil {
			st.Monitoring = cfg.Monitor.Status()
		}
		if len(res.Errors) > 0 {
			st.Errors = map[string]string{}
			for k, e := range res.Errors {
				st.Errors[k] = e.Error()
				log.Error("reconcile", "service", k, "err", e)
			}
		}
		if cfg.Updates != nil {
			cfg.Updates.Passed(slices.Sorted(maps.Keys(res.Errors)), false)
		}
		c, ok := client()
		if !ok {
			return
		}
		go func() {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := c.ReportStatus(rctx, st); err != nil && ctx.Err() == nil {
				log.Debug("status not reported", "err", err)
			} else if err == nil && cfg.Updates != nil {
				cfg.Updates.Passed(nil, true)
			}
		}()
	}

	enforce := func() bool { return have || len(cfg.System.Containers) > 0 }
	if enforce() {
		apply()
	}
	tickReleases()
	tick := time.NewTicker(cfg.Interval)
	defer tick.Stop()
	relTick := time.NewTicker(cfg.ReleaseTick)
	defer relTick.Stop()
	hostTick := time.NewTicker(cfg.HostTick)
	defer hostTick.Stop()
	certCheck := time.NewTimer(time.Minute)
	defer certCheck.Stop()
	// `docker compose up` replaces an adopted container by one that is not on
	// Caddy's network: its visitors must not wait for the next pass.
	var starts <-chan runtime.Started
	if src, ok := cfg.Runtime.(interface {
		Starts(context.Context) <-chan runtime.Started
	}); ok {
		starts = src.Starts(ctx)
	}
	if cfg.Headroom == nil {
		cfg.Headroom = hostHeadroomMB
	}
	oom := &oomHandler{Rule: resources.NewOOMRule(), Headroom: cfg.Headroom,
		Raise: func(ctx context.Context, service string, mb int, why string) error {
			c, ok := client()
			if !ok {
				return errors.New("no agent token yet")
			}
			return c.RaiseMemory(ctx, service, mb, why)
		}}
	// Cron and the caretaker run off this loop, which can be busy for minutes
	// (pulls, drains): they read the services the loop last applied.
	var cronServices atomic.Pointer[[]plan.Service]
	busyWith := func() string {
		if svcs := cronServices.Load(); svcs != nil {
			for _, s := range *svcs {
				if s.Candidate != nil {
					return "a release of " + s.Name + " is going on"
				}
			}
		}
		if cfg.Backups != nil && cfg.Backups.Busy() {
			return "a backup is running"
		}
		return ""
	}
	out := &outbox{queue: queue.Put, log: log}
	if src, ok := cfg.Runtime.(outageSource); ok {
		go func() {
			rv := &reviver{rt: src, log: log}
			for since := range src.Outages(ctx) {
				_ = out.put(emailNow(ctx, rv.revive(ctx, since), cfg.Mail, urgent))
			}
		}()
	}
	var crons *cronRunner
	if cfg.Jobs != nil {
		crons = newCronRunner(cfg.Jobs, out.put, time.Now())
		crons.keepIn(filepath.Dir(cfg.StatePath))
	}
	busyOrDrill := func() string {
		if cfg.Drills != nil && cfg.Drills.Running() {
			return "a drill is going on"
		}
		if key := crons.busy(); key != "" {
			return "the cron job " + key + " is running"
		}
		return busyWith()
	}
	if cfg.Reboot != nil && cfg.Reboot.Serves == nil {
		cfg.Reboot.Serves = func(service, rel string) bool {
			svcs := cronServices.Load()
			return svcs == nil || slices.ContainsFunc(*svcs, func(s plan.Service) bool {
				return s.ID() == service && s.Stable != nil && s.Stable.ReleaseID == rel
			})
		}
	}
	if cfg.Reboot != nil && cfg.Reboot.Busy == nil {
		cfg.Reboot.Busy = busyOrDrill
	}
	if cfg.Updates != nil && cfg.Updates.Busy == nil {
		cfg.Updates.Busy = busyOrDrill
	}
	var running atomic.Pointer[plan.Plan] // the plan as last applied, for the drills
	if have {
		p := current
		running.Store(&p)
	}
	// Off this loop: the server is asked for more memory, and while it hangs
	// nothing else would be started again.
	if src, ok := cfg.Runtime.(interface {
		OOMKills(context.Context) <-chan runtime.OOMKill
	}); ok {
		killsDone := make(chan struct{})
		defer func() { <-killsDone }()
		go func() {
			defer close(killsDone)
			for k := range src.OOMKills(ctx) {
				log.Warn("OOM kill", "service", k.Service)
				if cfg.Usage != nil {
					cfg.Usage.Killed(k.ID)
				}
				if p := running.Load(); p != nil {
					_ = out.put(oom.Kill(ctx, *p, k.Service, k.At))
				}
			}
		}()
	}
	if dr := cfg.Drills; dr != nil {
		dr.RT, dr.Probe, dr.Stats, dr.Log, dr.Plan, dr.Busy = cfg.Runtime, cfg.Probe, stats, log, running.Load, busyWith
		dr.Put = func(evs []release.Event) { _ = out.put(evs) }
		dr.NoCare = cfg.Care == nil
		drillsDone := make(chan struct{})
		defer func() { <-drillsDone }() // a frozen copy is woken first
		go func() {
			defer close(drillsDone)
			dr.Run(ctx)
		}()
	}
	go answerLoop(ctx, client, answerer{rt: cfg.Runtime, backups: cfg.Backups, reboot: cfg.Reboot, clean: cfg.Clean, updates: cfg.Updates, drills: cfg.Drills}, log)
	if have {
		svcs := current.Services // its own variable: the loop overwrites current
		cronServices.Store(&svcs)
	}
	if cfg.Jobs != nil {
		cronDone := make(chan struct{})
		defer func() { <-cronDone }()
		go func() {
			defer close(cronDone)
			defer crons.wait() // a cancelled ctx stops the jobs
			crons.sweep(ctx, cfg.Runtime)
			t := time.NewTicker(10 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case now := <-t.C:
					if svcs := cronServices.Load(); svcs != nil {
						crons.tick(ctx, now, *svcs)
					}
				}
			}
		}()
	}
	if care := cfg.Care; care != nil {
		care.RT, care.Probe, care.Stats, care.Log = cfg.Runtime, cfg.Probe, stats, log
		care.StatePath = filepath.Join(filepath.Dir(cfg.StatePath), "care.json")
		careDone := make(chan struct{})
		defer func() { <-careDone }()
		go func() {
			defer close(careDone)
			care.Run(ctx, func() []plan.Service {
				if svcs := cronServices.Load(); svcs != nil {
					return *svcs
				}
				return nil
			}, cfg.System.Containers, func(evs []release.Event) {
				for _, e := range evs {
					log.Warn("caretaker", "service", e.Service, "kind", e.Kind, "message", e.Message)
				}
				_ = out.put(emailNow(ctx, evs, cfg.Mail, urgent))
			})
		}()
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case p := <-incoming:
			if err := p.Validate(); err != nil {
				log.Error("ignoring invalid plan from server", "revision", p.Revision, "err", err)
				continue
			}
			if have && p.Revision == current.Revision {
				continue // sent again, as on every reconnect
			}
			if have && p.Revision < current.Revision {
				log.Warn("ignoring a plan older than the stored one; was the server reset?",
					"offered", p.Revision, "stored", current.Revision)
				continue
			}
			if err := store.Save(p); err != nil {
				log.Error("cannot store plan; keeping the previous one", "revision", p.Revision, "err", err)
				continue
			}
			current, have = p, true
			svcs := p.Services
			cronServices.Store(&svcs)
			running.Store(&p)
			polled.often.Store(releasesSelf(p)) // before lastRev, which the next poll reads first
			lastRev.Store(p.Revision)
			log.Info("applying plan", "revision", p.Revision)
			apply()
			tickReleases()
		case <-tick.C:
			if enforce() {
				apply()
			}
		case <-relTick.C:
			tickReleases()
		case now := <-hostTick.C:
			if cfg.Pressure != nil {
				evs := cfg.Pressure.Check(now)
				for _, e := range evs {
					log.Warn("host", "kind", e.Kind, "message", e.Message)
				}
				_ = out.put(emailNow(ctx, evs, cfg.Mail, urgent))
			}
			if cfg.Presence != nil { // before Reboot, which forgets that it was planned
				_ = out.put(cfg.Presence.Tick())
			}
			if cfg.Reboot != nil {
				evs := cfg.Reboot.Tick(ctx)
				for _, e := range evs {
					log.Warn("host", "kind", e.Kind, "message", e.Message)
				}
				_ = out.put(evs)
			}
			if cfg.Updates != nil {
				evs := cfg.Updates.Tick(ctx)
				for _, e := range evs {
					log.Warn("host", "kind", e.Kind, "message", e.Message)
				}
				_ = out.put(evs)
			}
			if cfg.Clean != nil && have {
				low := cfg.Pressure != nil && cfg.Pressure.DiskFilling()
				needed := cfg.System.Containers
				if cfg.Monitor != nil && current.Monitoring != nil {
					needed = append(slices.Clone(needed), observe.Images()...)
				}
				evs := cfg.Clean.Tick(ctx, current, needed, low)
				for _, e := range evs {
					log.Info("cleaned", "message", e.Message)
				}
				_ = out.put(evs)
			}
			if cfg.Ballast != nil && cfg.Pressure != nil {
				if err := cfg.Ballast.Tick(ctx, cfg.Pressure.Host); err != nil {
					log.Error("ballast", "err", err)
				}
			}
		case <-certCheck.C:
			certCheck.Reset(24 * time.Hour)
			if cfg.Certs != nil && have {
				var hosts []string
				for _, r := range current.Routes {
					hosts = append(hosts, r.Hosts...)
				}
				if d := current.Dashboard; d != nil && cfg.Door != nil && !slices.Contains(hosts, d.Host) {
					hosts = append(hosts, d.Host)
				}
				// Off the loop: a handshake per host can take a while.
				go func(hosts []string) {
					_ = out.put(cfg.Certs.Check(ctx, hosts))
				}(hosts)
			}
		case st, ok := <-starts:
			if !ok {
				starts = nil
				continue
			}
			if slices.ContainsFunc(current.Adopted, func(a plan.Adopted) bool { return isAdopted(a, st) }) {
				followAdopted()
			}
		}
	}
}

// hostHeadroomMB is the host's available memory less a reserve, from
// /proc/meminfo (0 where there is none).
func hostHeadroomMB() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	return headroomMB(f)
}

// emailSelf emails the failures and reverts of Zyphron's own server (self)
// through send, and marks those sent so the server does not send them again.
func emailSelf(ctx context.Context, evs []release.Event, self map[string]bool, send func(context.Context, release.Event) error) []release.Event {
	return emailNow(ctx, evs, send, func(e release.Event) bool {
		return self[e.Service] && (e.Kind == release.KindFailed || e.Kind == release.KindRolledBack)
	})
}

// emailNow emails the events which picks through send, and marks those sent.
func emailNow(ctx context.Context, evs []release.Event, send func(context.Context, release.Event) error, which func(release.Event) bool) []release.Event {
	if send == nil {
		return evs
	}
	out := slices.Clone(evs)
	for i, e := range out {
		if !which(e) {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out[i].Notified = send(sctx, e) == nil
		cancel()
	}
	return out
}

// authProber probes with the agent's token (proxy.Prober).
type authProber interface {
	ProbeAuth(ctx context.Context, upstream, path, token string) (int, error)
}

// whoami asks a new server of Zyphron's own whether it knows the agent's token.
func whoami(p release.Prober, client func() (Client, bool)) func(context.Context, string) (int, error) {
	ap, ok := p.(authProber)
	if !ok {
		return nil
	}
	return func(ctx context.Context, upstream string) (int, error) {
		c, ok := client()
		if !ok {
			return 0, errors.New("the agent has no token yet")
		}
		return ap.ProbeAuth(ctx, upstream, "/v1/whoami", c.Token)
	}
}

// pollRecord is the last successful long-poll: when it began and which
// release of Zyphron's server answered it.
type pollRecord struct {
	mu       sync.Mutex
	began    time.Time
	servedBy string
	often    atomic.Bool // the keeper waits for one: polls are short
}

// keeperPoll is how long a poll waits while the self-deploy keeper needs one
// that began after its switch: the one under way then ends soon, and so does
// the next.
const keeperPoll = 5 * time.Second

// releasesSelf reports whether p has a release of Zyphron's own server going on.
func releasesSelf(p plan.Plan) bool {
	return slices.ContainsFunc(p.Services, func(s plan.Service) bool { return s.SelfDeploy && s.Candidate != nil })
}

func (r *pollRecord) set(began time.Time, servedBy string) {
	r.mu.Lock()
	r.began, r.servedBy = began, servedBy
	r.mu.Unlock()
}

// by reports whether a poll begun after since was answered by release.
func (r *pollRecord) by(release string, since time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.servedBy == release && r.began.After(since)
}

// fetchLoop long-polls for plans. polled records each successful poll: the
// self-deploy keeper counts only a poll begun after its switch and answered
// by the new server.
func fetchLoop(ctx context.Context, cfg Config, client func() (Client, bool), lastRev *atomic.Int64, polled *pollRecord, out chan<- plan.Plan) {
	backoff, refused := cfg.RetryMin, cfg.RetryMin
	var sent int64
	warnedNoToken := false
	for ctx.Err() == nil {
		c, ok := client()
		if !ok {
			if !warnedNoToken {
				cfg.Logger.Warn("no agent token yet; enforcing system components only", "token_file", cfg.TokenFile)
				warnedNoToken = true
			}
			sleep(ctx, cfg.RetryMax)
			continue
		}
		after := lastRev.Load()
		wait := cfg.LongPoll
		if polled.often.Load() {
			wait = min(wait, keeperPoll)
		}
		began := time.Now()
		p, ok, servedBy, err := c.FetchPlanServed(ctx, after, wait)
		if err == nil {
			polled.set(began, servedBy)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, ErrServerBehind) {
				cfg.Logger.Error("the server's plans are older than this agent's; new plans will be accepted once the server stores one above it",
					"agent_revision", after, "err", err)
			} else {
				cfg.Logger.Warn("server unreachable; enforcing the stored plan", "err", err, "retry_in", backoff)
			}
			sleep(ctx, backoff)
			backoff = min(backoff*2, cfg.RetryMax)
			continue
		}
		backoff = cfg.RetryMin
		if !ok {
			continue
		}
		select {
		case out <- p:
		case <-ctx.Done():
			return
		}
		if p.Revision <= after || p.Revision == sent || p.Validate() != nil {
			// The server keeps offering something we will not take, or cannot
			// store (the disk is full); don't spin.
			sleep(ctx, refused)
			refused = min(refused*2, cfg.RetryMax)
		} else {
			refused = cfg.RetryMin
		}
		sent = p.Revision
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func routesHash(r []plan.Route) [32]byte {
	b, _ := json.Marshal(r)
	return sha256.Sum256(b)
}

// effectiveRoutes expands routes that name plan services into the running
// version containers with the release machine's weights. A route left with no
// upstream is left out while its first deploy starts, rather than failing the
// whole proxy config; one that served before answers 503.
func effectiveRoutes(ctx context.Context, rt runtime.Runtime, p plan.Plan, weights map[string]map[string]int, warm *warming) ([]plan.Route, error) {
	if len(p.Services) == 0 {
		return p.Routes, nil
	}
	obs, err := rt.List(ctx)
	if err != nil {
		return nil, err
	}
	running := map[string]bool{}
	for _, o := range obs {
		if o.Running && o.Labels[LabelRelease] != "" {
			running[o.Name] = true
		}
	}
	services := map[string]plan.Service{}
	for _, s := range p.Services {
		services[s.ID()] = s
	}
	if warm != nil {
		warm.leaveOut(ctx, services, obs, running)
	}
	out := make([]plan.Route, 0, len(p.Routes))
	for i, r := range p.Routes {
		r.Upstreams = expandUpstreams(r, services, running, weights)
		if len(r.Upstreams) == 0 && slices.ContainsFunc(p.Routes[i].Upstreams, func(u plan.Upstream) bool { return serves(weights[u.Service]) }) {
			r.Down = true // it had visitors: they get a 503, not "no such site"
		}
		if len(r.Upstreams) > 0 || r.Down {
			r.HTTP = expandPaths(r.HTTP, services, running, weights)
			out = append(out, r)
		}
	}
	return out, nil
}

// serves reports whether a version with these weights had visitors.
func serves(weights map[string]int) bool {
	for _, w := range weights {
		if w > 0 {
			return true
		}
	}
	return false
}

// removeOrphanVersions removes the version containers of services no longer in
// the plan, and their release commands.
func removeOrphanVersions(ctx context.Context, rt runtime.Runtime, inPlan map[string]bool) error {
	obs, err := rt.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range obs {
		service, _, command := strings.Cut(o.Labels[release.LabelCommand], "/")
		if !command {
			service = o.Labels[LabelService]
		}
		if !command && (o.Labels[LabelManaged] != "true" || o.Labels[LabelRelease] == "") || inPlan[service] {
			continue
		}
		if o.Running {
			if err := rt.Stop(ctx, o.ID, 30*time.Second); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := rt.Remove(ctx, o.ID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func tailInto(ctx context.Context, path string, add func(metrics.Sample), log *slog.Logger) {
	samples := make(chan metrics.Sample, 1024)
	go func() {
		for {
			if err := metrics.Tail(ctx, path, samples); err != nil {
				log.Error("access log", "path", path, "err", err)
			}
			if ctx.Err() != nil {
				return
			}
			sleep(ctx, 5*time.Second)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case s := <-samples:
			add(s)
		}
	}
}

// deliverMetrics sends the kept minutes, twice a minute.
func deliverMetrics(ctx context.Context, client func() (Client, bool), q *usage.Queue, log *slog.Logger) {
	for ctx.Err() == nil {
		if c, ok := client(); ok {
			if err := q.Deliver(ctx, c.PostMetrics); err != nil && ctx.Err() == nil {
				log.Debug("metrics not delivered yet", "err", err)
			}
		}
		sleep(ctx, 30*time.Second)
	}
}

// deliverLoop sends queued events whenever there is a token, with backoff while
// the server is unreachable.
func deliverLoop(ctx context.Context, cfg Config, client func() (Client, bool), q *EventQueue) {
	backoff := cfg.RetryMin
	for ctx.Err() == nil {
		wait := cfg.ReleaseTick
		if c, ok := client(); ok {
			if err := q.Deliver(ctx, c); err != nil {
				if ctx.Err() != nil {
					return
				}
				cfg.Logger.Debug("events not delivered yet", "err", err)
				wait = backoff
				backoff = min(backoff*2, cfg.RetryMax)
			} else {
				backoff = cfg.RetryMin
			}
		}
		sleep(ctx, wait)
	}
}
