package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// ProxyApplier pushes routes to the edge proxy (proxy.Applier satisfies it).
type ProxyApplier interface {
	Apply(ctx context.Context, routes []plan.Route) error
}

// Config configures the agent loop. Zero durations take the defaults.
type Config struct {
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
	System    plan.Plan    // bootstrap components (LoadSystem), enforced even without a server plan
	Reconcile Options      // zero value means DefaultOptions
	Logger    *slog.Logger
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
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
}

// Run enforces the last known plan every Interval and applies newer valid plans
// from the server. It keeps enforcing the stored plan while the server is
// unreachable, and returns when ctx ends.
func Run(ctx context.Context, cfg Config) error {
	cfg.defaults()
	log := cfg.Logger
	store := Store{Path: cfg.StatePath}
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
	if have {
		lastRev.Store(current.Revision)
	}

	incoming := make(chan plan.Plan, 1)
	go fetchLoop(ctx, cfg, client, &lastRev, incoming)

	rec := NewReconciler(cfg.Runtime, cfg.Reconcile)
	var routesApplied [32]byte
	proxyOK := false
	applyProxy := func(ctx context.Context) error {
		if cfg.Proxy == nil || !have { // no server plan yet: leave Caddy's config alone
			return nil
		}
		h := routesHash(current.Routes)
		if proxyOK && h == routesApplied {
			return nil
		}
		if err := cfg.Proxy.Apply(ctx, current.Routes); err != nil {
			proxyOK = false
			return err
		}
		proxyOK, routesApplied = true, h
		return nil
	}
	apply := func() {
		effective, conflicts := MergeSystem(cfg.System, current)
		// Without a server plan only system components are touched, so an empty,
		// missing or unreadable state file never removes apps.
		res := rec.Pass(ctx, effective, PassOptions{SystemOnly: !have, BeforeRetire: applyProxy})
		for k, e := range conflicts {
			res.Errors[k] = e
		}
		if _, failed := res.Errors["proxy"]; !failed {
			if err := applyProxy(ctx); err != nil {
				res.Errors["proxy"] = err
			}
		}
		st := plan.Status{Revision: current.Revision, Started: res.Started, Replaced: res.Replaced,
			Removed: res.Removed, ObservedAt: time.Now().UTC()}
		if len(res.Errors) > 0 {
			st.Errors = map[string]string{}
			for k, e := range res.Errors {
				st.Errors[k] = e.Error()
				log.Error("reconcile", "service", k, "err", e)
			}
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
			}
		}()
	}

	enforce := func() bool { return have || len(cfg.System.Containers) > 0 }
	if enforce() {
		apply()
	}
	tick := time.NewTicker(cfg.Interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case p := <-incoming:
			if err := p.Validate(); err != nil {
				log.Error("ignoring invalid plan from server", "revision", p.Revision, "err", err)
				continue
			}
			if have && p.Revision <= current.Revision {
				log.Warn("ignoring a plan that is not newer than the stored one; was the server reset?",
					"offered", p.Revision, "stored", current.Revision)
				continue
			}
			if err := store.Save(p); err != nil {
				log.Error("cannot store plan; keeping the previous one", "revision", p.Revision, "err", err)
				continue
			}
			current, have = p, true
			lastRev.Store(p.Revision)
			log.Info("applying plan", "revision", p.Revision)
			apply()
		case <-tick.C:
			if enforce() {
				apply()
			}
		}
	}
}

func fetchLoop(ctx context.Context, cfg Config, client func() (Client, bool), lastRev *atomic.Int64, out chan<- plan.Plan) {
	backoff := cfg.RetryMin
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
		p, ok, err := c.FetchPlan(ctx, after, cfg.LongPoll)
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
		if p.Revision <= after || p.Validate() != nil {
			// The server keeps offering something we will not take; don't spin.
			sleep(ctx, cfg.RetryMin)
		}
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

func withErr(m map[string]string, k string, err error) map[string]string {
	if m == nil {
		m = map[string]string{}
	}
	m[k] = err.Error()
	return m
}
