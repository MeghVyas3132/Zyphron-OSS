package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Feed kinds of the caretaker. The incidents have a ".resolved" counterpart.
const (
	KindServiceDown   = "incident.service_down"   // no copy serves: time the service was away
	KindCopyDown      = "incident.copy_down"      // a copy stays broken; others serve
	KindErrorsHigh    = "incident.errors_high"    // visitors get server errors, with no release running
	KindDockerDown    = "incident.docker_down"    // the agent cannot reach Docker
	KindEdgeDown      = "incident.edge_down"      // no app at all answers through Caddy
	KindComponentDown = "incident.component_down" // Postgres, Caddy, ... is not healthy
	KindCareRestarted = "care.restarted"          // a copy that stopped answering was restarted
	KindCareGaveUp    = "care.gave_up"            // restarts did not help; the owner is needed
)

// Restarter restarts a container in place (runtime.Docker satisfies it).
type Restarter interface {
	Restart(ctx context.Context, id string, timeout time.Duration) error
}

// Caretaker looks after live services when no release is running (the release
// machine judges those): a copy that stops answering is restarted, a bounded
// number of times, and what a restart does not fix becomes one incident that is
// closed when the service recovers. What it reported survives an agent restart.
//
// It never restarts adopted containers or Zyphron's own components.
type Caretaker struct {
	RT        runtime.Runtime
	Probe     release.Prober      // nil: container health only
	Stats     release.StatsSource // nil: no error-rate rule
	StatePath string              // "" keeps the state in memory
	Now       func() time.Time
	Log       *slog.Logger

	Hold     time.Duration // failing this long counts (default 1 min)
	Grace    time.Duration // time a restarted copy gets to come up (default 2 min)
	Every    time.Duration // how often Run looks (default 15 s)
	Settle   time.Duration // answering this long is recovered (default 30 s)
	Restarts int           // restarts of a copy before giving up (default 3), then one an hour

	st     *careState
	began  time.Time            // first Tick: the error-rate window is empty before it
	since  map[string]time.Time // container name -> failing since
	okFrom map[string]time.Time // service -> every copy ready since
	upFrom map[string]time.Time // service -> some copy ready since
	seen   map[string]bool      // containers seen before: a new one gets Grace
	acted  bool                 // this Tick restarted something
}

type careState struct {
	Open       map[string]time.Time   `json:"open,omitempty"`     // "<kind> <service>" -> opened
	Restarted  map[string][]time.Time `json:"restarts,omitempty"` // copy -> restarts of this spell
	GaveUp     map[string]bool        `json:"gave_up,omitempty"`
	DockerFrom time.Time              `json:"docker_from,omitzero"` // Docker unreachable since
}

// Error-rate rule: at least errMinRequests in errWindow, of which this share
// failed; closed again below half of it.
const (
	errWindow      = 10 * time.Minute
	errMinRequests = 50
	errRate        = 0.05
)

func (c *Caretaker) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	set(&c.Hold, time.Minute)
	set(&c.Grace, 2*time.Minute)
	set(&c.Settle, 30*time.Second)
	set(&c.Every, 15*time.Second)
	if c.Restarts == 0 {
		c.Restarts = 3
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	if c.st == nil {
		c.st = &careState{}
		if err := loadJSON(c.StatePath, c.st); err != nil {
			c.Log.Error("caretaker state unreadable; starting afresh", "err", err)
			c.st = &careState{}
		}
		c.began = c.Now()
		c.since, c.okFrom, c.seen = map[string]time.Time{}, map[string]time.Time{}, map[string]bool{}
		c.upFrom = map[string]time.Time{}
	}
	if c.st.Open == nil {
		c.st.Open = map[string]time.Time{}
	}
	if c.st.Restarted == nil {
		c.st.Restarted = map[string][]time.Time{}
	}
	if c.st.GaveUp == nil {
		c.st.GaveUp = map[string]bool{}
	}
}

// copyState is one replica as the caretaker finds it.
type copyState struct {
	name, id string
	running  bool
	ready    bool
	unknown  bool // could not be judged (Docker or Caddy's probe endpoint failed)
	viaEdge  bool // Docker calls it healthy; only the request through Caddy fails
	why      string
}

// Run ticks until ctx ends. It is apart from the agent's loop, which a slow
// pull or a release can keep busy for minutes. services is nil before the
// first plan.
func (c *Caretaker) Run(ctx context.Context, services func() []plan.Service, system []plan.Container, put func([]release.Event)) {
	c.defaults()
	t := time.NewTicker(c.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			put(c.Tick(ctx, services(), system))
		}
	}
}

// Tick looks at everything once and returns the events due.
func (c *Caretaker) Tick(ctx context.Context, services []plan.Service, system []plan.Container) []release.Event {
	c.defaults()
	now := c.Now()
	c.acted = false
	var out []release.Event
	defer func() {
		if err := saveJSON(c.StatePath, c.st); err != nil {
			c.Log.Error("save the caretaker's state", "err", err)
		}
	}()
	add := func(service, kind, msg string, nums map[string]float64) {
		out = append(out, release.Event{ID: fmt.Sprintf("care-%s-%s-%d", service, kind, now.UnixNano()), Service: service,
			Kind: kind, Message: msg, Numbers: nums, At: now.UTC()})
	}
	open := func(service, kind, msg string, nums map[string]float64) {
		if _, ok := c.st.Open[kind+" "+service]; !ok {
			c.st.Open[kind+" "+service] = now
			add(service, kind, msg, nums)
		}
	}
	closeIt := func(service, kind, msg string) {
		if at, ok := c.st.Open[kind+" "+service]; ok {
			delete(c.st.Open, kind+" "+service)
			add(service, kind+".resolved", fmt.Sprintf("%s after %s", msg, now.Sub(at).Round(time.Second)), nil)
		}
	}

	obs, err := c.RT.List(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if c.st.DockerFrom.IsZero() {
			c.st.DockerFrom = now
		}
		if now.Sub(c.st.DockerFrom) >= c.Hold {
			open("host", KindDockerDown, fmt.Sprintf("the agent cannot reach Docker: %v. Running apps may still serve, but nothing can be started or restarted", err), nil)
		}
		return out
	}
	c.st.DockerFrom = time.Time{}
	closeIt("host", KindDockerDown, "Docker answers again")
	byName, byService := map[string]runtime.Observed{}, map[string][]runtime.Observed{}
	for _, o := range obs {
		byName[o.Name] = o
		if o.Labels[LabelManaged] == "true" {
			byService[o.Labels[LabelService]] = append(byService[o.Labels[LabelService]], o)
		}
	}

	c.components(ctx, now, system, byService, open, closeIt)

	// Every copy of every service that has no release running.
	copies := map[string][]copyState{}
	known := map[string]bool{}
	webDown, web := 0, 0
	for _, s := range services {
		known[s.ID()] = true
		if s.Stable == nil || s.Candidate != nil {
			continue
		}
		list := c.look(ctx, s, byName)
		if ctx.Err() != nil {
			return out // stopping: these failures are ours
		}
		copies[s.ID()] = list
		if s.Port != 0 && c.Probe != nil {
			web++
			if !slices.ContainsFunc(list, func(x copyState) bool { return !x.viaEdge }) {
				webDown++
			}
		}
	}
	// Every app failing at once, while Docker calls them healthy, has one cause,
	// and it is not in the apps: restarting them all would only make it worse.
	edge := web >= 2 && webDown == web
	if edge {
		if c.since["edge"].IsZero() {
			c.since["edge"] = now
		}
		if now.Sub(c.since["edge"]) >= c.Hold {
			open("host", KindEdgeDown, fmt.Sprintf("none of the %d apps answers through Caddy, though their containers run: look at Caddy, Docker's networks, and what all of them depend on, such as a database. No app was restarted", web), nil)
		}
	} else {
		delete(c.since, "edge")
		closeIt("host", KindEdgeDown, "apps answer through Caddy again")
	}

	for _, s := range services {
		list, ok := copies[s.ID()]
		if !ok {
			continue
		}
		c.service(ctx, now, s, list, edge, add, open, closeIt)
		c.errorRate(now, s, open, closeIt)
	}

	// A service that was removed has no incident any more.
	for key := range maps.Clone(c.st.Open) {
		kind, svc, _ := strings.Cut(key, " ")
		if (kind == KindServiceDown || kind == KindCopyDown || kind == KindErrorsHigh) && !known[svc] {
			closeIt(svc, kind, "the service was removed")
		}
	}
	live := map[string]bool{}
	for _, s := range services {
		if s.Stable != nil {
			for i := 1; i <= s.ReplicaCount(); i++ {
				live[fmt.Sprintf("%s-%s-%d", s.ID(), s.Stable.ReleaseID, i)] = true
			}
		}
	}
	// Restarts count towards the limit for an hour after the last, so a copy
	// that hangs again and again is reported and not restarted for ever.
	maps.DeleteFunc(c.st.Restarted, func(name string, at []time.Time) bool {
		return !live[name] || c.since[name].IsZero() && now.Sub(at[len(at)-1]) > time.Hour
	})
	maps.DeleteFunc(c.st.GaveUp, func(svc string, _ bool) bool { return !known[svc] })
	maps.DeleteFunc(c.okFrom, func(svc string, _ time.Time) bool { return !known[svc] })
	maps.DeleteFunc(c.upFrom, func(svc string, _ time.Time) bool { return !known[svc] })
	gone := func(name string) bool { _, ok := byName[name]; return !ok }
	maps.DeleteFunc(c.seen, func(name string, _ bool) bool { return gone(name) })
	maps.DeleteFunc(c.since, func(name string, _ time.Time) bool {
		return gone(name) && name != "edge" && !strings.HasPrefix(name, "component ") && !slices.ContainsFunc(services, func(s plan.Service) bool {
			return strings.HasPrefix(name, s.ID()+"-") // a copy that is missing, not removed
		})
	})
	return out
}

// look judges each copy of s's live version.
func (c *Caretaker) look(ctx context.Context, s plan.Service, byName map[string]runtime.Observed) []copyState {
	var out []copyState
	for i := 1; i <= s.ReplicaCount(); i++ {
		st := copyState{name: fmt.Sprintf("%s-%s-%d", s.ID(), s.Stable.ReleaseID, i)}
		o, ok := byName[st.name]
		st.id, st.running = o.ID, o.Running
		switch {
		case !ok:
			st.why = "its container is missing"
		case !o.Running:
			st.why = "its container keeps stopping"
		default:
			healthy, err := c.RT.Healthy(ctx, o.ID)
			switch {
			case err != nil:
				st.unknown = true
			case !healthy:
				st.why = "its container fails its health check or has just crashed"
			default:
				c.ask(ctx, s, &st)
			}
		}
		out = append(out, st)
	}
	return out
}

// ask sends a request to the copy, through Caddy as visitors' requests go.
func (c *Caretaker) ask(ctx context.Context, s plan.Service, st *copyState) {
	if c.Probe == nil || s.Port == 0 {
		st.ready = true
		return
	}
	path := s.HealthPath
	if path == "" {
		path = "/"
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	code, err := c.Probe.Probe(pctx, fmt.Sprintf("%s:%d", st.name, s.Port), path)
	var ne net.Error
	switch {
	case err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()):
		st.why, st.viaEdge = "it does not answer within 5 seconds", true
	case err != nil:
		st.unknown = true // Caddy's probe endpoint itself failed: says nothing about the app
	case code >= 500:
		st.why, st.viaEdge = fmt.Sprintf("it answers %s with status %d", path, code), true
	default:
		st.ready = true
	}
}

// service restarts what needs it and opens or closes s's incident.
func (c *Caretaker) service(ctx context.Context, now time.Time, s plan.Service, list []copyState, edge bool,
	add func(service, kind, msg string, nums map[string]float64), open func(service, kind, msg string, nums map[string]float64), closeIt func(service, kind, msg string)) {
	id := s.ID()
	ready, held := 0, []copyState{}
	allReady, unsure := true, false
	for _, x := range list {
		if x.id != "" && !c.seen[x.name] {
			c.seen[x.name] = true
			if !x.ready { // just started: it gets time to come up
				c.since[x.name] = now.Add(c.Grace - c.Hold)
			}
		}
		switch {
		case x.unknown:
			allReady, unsure = false, true
		case x.ready:
			ready++
			delete(c.since, x.name)
		default:
			allReady = false
			if c.since[x.name].IsZero() {
				c.since[x.name] = now
			}
			if now.Sub(c.since[x.name]) >= c.Hold {
				held = append(held, x)
			}
		}
	}
	if ready == 0 {
		if !unsure {
			delete(c.upFrom, id)
		}
	} else if c.upFrom[id].IsZero() {
		c.upFrom[id] = now
	}
	if allReady {
		if c.okFrom[id].IsZero() {
			c.okFrom[id] = now
		}
		if now.Sub(c.okFrom[id]) >= c.Settle {
			closeIt(id, KindServiceDown, "every copy answers again")
			closeIt(id, KindCopyDown, "every copy answers again")
			delete(c.st.GaveUp, id)
		}
		return
	}
	delete(c.okFrom, id)
	if len(held) == 0 || edge {
		return
	}
	bad := held[0]
	copies := fmt.Sprintf("%d of %d copies serve", ready, len(list))
	broken := KindCopyDown
	if _, down := c.st.Open[KindServiceDown+" "+id]; ready == 0 && (down || !unsure) {
		broken = KindServiceDown
		if !unsure {
			open(id, KindServiceDown, fmt.Sprintf("%s is down: %s", id, bad.why), nil)
		}
	} else if down && ready > 0 && now.Sub(c.upFrom[id]) >= c.Settle { // visitors are served again
		closeIt(id, KindServiceDown, fmt.Sprintf("%s answers again (%s)", id, copies))
	}
	restarter, can := c.RT.(Restarter)
	// A stopped or missing copy is started again by the release machine.
	i := slices.IndexFunc(held, func(x copyState) bool { return x.running && len(c.st.Restarted[x.name]) < c.Restarts })
	if i < 0 { // all had their share
		i = slices.IndexFunc(held, func(x copyState) bool { return x.running })
	}
	if s.NoHeal || !can || i < 0 {
		open(id, broken, fmt.Sprintf("a copy of %s is broken: %s (%s)", id, bad.why, copies), nil)
		return
	}
	bad = held[i]
	past := c.st.Restarted[bad.name]
	if n := len(past); n >= c.Restarts {
		if !c.st.GaveUp[id] {
			c.st.GaveUp[id] = true
			open(id, broken, fmt.Sprintf("a copy of %s is broken: %s (%s)", id, bad.why, copies), nil)
			add(id, KindCareGaveUp, fmt.Sprintf("%s was restarted %d times and still fails: %s. It needs you: look at its logs (docker logs %s), what it depends on, or go back to an earlier release. Zyphron now tries once an hour",
				bad.name, n, bad.why, bad.name), nil)
		}
		if now.Sub(past[n-1]) < time.Hour {
			return
		}
	}
	if c.acted {
		return // one restart a Tick: apps that failed together must not all start at once
	}
	c.acted = true
	if err := restarter.Restart(ctx, bad.id, 30*time.Second); err != nil {
		c.Log.Error("restart", "container", bad.name, "err", err)
		open(id, broken, fmt.Sprintf("a copy of %s is broken (%s) and could not be restarted: %v", id, bad.why, err), nil)
		c.since[bad.name] = now // try again after Hold
		return
	}
	c.st.Restarted[bad.name] = append(past, now)
	c.since[bad.name] = now.Add(c.Grace - c.Hold)
	add(id, KindCareRestarted, fmt.Sprintf("restarted %s: %s (%s)", bad.name, bad.why, copies), nil)
}

// errorRate watches what visitors get from a service nobody is releasing.
func (c *Caretaker) errorRate(now time.Time, s plan.Service, open func(service, kind, msg string, nums map[string]float64), closeIt func(service, kind, msg string)) {
	if c.Stats == nil || s.Port == 0 {
		return
	}
	st := c.Stats.Stats(release.Upstreams(s, s.Stable.ReleaseID), now.Add(-errWindow))
	switch {
	case st.Requests >= errMinRequests && st.ErrorRate >= errRate:
		open(s.ID(), KindErrorsHigh, fmt.Sprintf("%.1f%% of %d requests to %s in 10 minutes ended in a server error, with no release running", st.ErrorRate*100, st.Requests, s.ID()),
			map[string]float64{"requests": float64(st.Requests), "error_rate": st.ErrorRate, "p95_ms": float64(st.P95.Milliseconds())})
	// No visitors are no proof that it works again.
	case st.Requests > 0 && st.ErrorRate < errRate/2 && now.Sub(c.began) >= errWindow:
		closeIt(s.ID(), KindErrorsHigh, "server errors are back to normal")
	}
}

// components reports Zyphron's own containers that are not healthy. The
// reconciler recreates missing ones; a database is never restarted by a rule.
func (c *Caretaker) components(ctx context.Context, now time.Time, system []plan.Container, byService map[string][]runtime.Observed,
	open func(service, kind, msg string, nums map[string]float64), closeIt func(service, kind, msg string)) {
	for _, comp := range system {
		ok, why := false, "its container is missing or stopped"
		for _, o := range byService[comp.Service] {
			if !o.Running {
				continue
			}
			healthy, err := c.RT.Healthy(ctx, o.ID)
			if err != nil {
				return // unknown
			}
			if ok = healthy; ok {
				break
			}
			why = "its container is not healthy"
		}
		key := "component " + comp.Service
		if ok {
			delete(c.since, key)
			closeIt(comp.Service, KindComponentDown, comp.Service+" is healthy again")
			continue
		}
		if c.since[key].IsZero() {
			c.since[key] = now
		}
		if now.Sub(c.since[key]) >= max(c.Hold, c.Grace) {
			open(comp.Service, KindComponentDown, fmt.Sprintf("%s, a part of Zyphron itself, is down: %s. See docker logs on the server", comp.Service, why), nil)
		}
	}
}

// urgent says which events the agent emails itself, before queueing them: the
// server that would may be what is down.
func urgent(e release.Event) bool {
	return strings.HasPrefix(e.Kind, KindDockerDown) || strings.HasPrefix(e.Kind, KindEdgeDown) || strings.HasPrefix(e.Kind, KindComponentDown) ||
		// Postgres stops on a full disk, and with it the server that would send this.
		strings.HasPrefix(e.Kind, resources.KindDiskLow) || strings.HasPrefix(e.Kind, resources.KindInodesLow)
}

// loadJSON reads a state file into v; a missing one ("" too) leaves v as it is.
func loadJSON(path string, v any) error {
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// saveJSON writes v to a state file, atomically, when it changed.
func saveJSON(path string, v any) error {
	if path == "" {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil && string(old) == string(b) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
