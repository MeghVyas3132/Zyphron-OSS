package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Event kinds of drills.
const (
	KindDrillStarted = "drill.started"
	KindDrillDone    = "drill.done"
)

const (
	drillRate     = 200 // requests a second, unless the owner says otherwise
	drillMostRate = 500
	drillFlying   = 128 // requests without an answer yet
	drillFailing  = 0.05
	drillFew      = 20 // requests before a share of failures means anything
	drillSlow     = time.Second
	drillPressure = 60 // % of the time something waited for a CPU
	drillMemory   = 10 // % of the machine's that must stay free
)

// signaler is a Runtime that can end or freeze a container's process.
type signaler interface {
	Signal(ctx context.Context, id, signal string) error
}

// Drills tries live services out when the owner asks: more and more requests, or
// a copy that ends or hangs. One at a time, never next to a release, and it
// stops at the first sign that visitors of any site could notice more than
// what was asked for.
type Drills struct {
	RT    runtime.Runtime
	Probe release.Prober
	Stats release.StatsSource
	// Plan is what runs now; nil before the first plan.
	Plan func() *plan.Plan
	// Busy says in words what a drill must not disturb ("" for nothing).
	Busy func() string
	// NoCare: nothing restarts a copy that hangs.
	NoCare bool
	// Memory and Pressure read the machine. Nil: not watched.
	Memory   func() (total, available uint64, err error)
	Pressure func() (float64, error)
	// Visit asks for a page as a visitor does, through Caddy's public side.
	Visit func(ctx context.Context, host, path string) (int, error)
	Put   func([]release.Event)
	Log   *slog.Logger

	Step  time.Duration // of a load drill at one rate (default 8 s)
	Pause time.Duration // between looks at a copy (default 500 ms)
	Wait  time.Duration // for a copy to answer again (default 5 min)

	once  sync.Once
	start chan struct{}
	mu    sync.Mutex
	st    plan.DrillStatus
	stop  context.CancelFunc
}

func (d *Drills) defaults() {
	d.once.Do(func() {
		d.start = make(chan struct{}, 1)
		set := func(v *time.Duration, to time.Duration) {
			if *v == 0 {
				*v = to
			}
		}
		set(&d.Step, 8*time.Second)
		set(&d.Pause, 500*time.Millisecond)
		set(&d.Wait, 5*time.Minute)
		if d.Log == nil {
			d.Log = slog.New(slog.DiscardHandler)
		}
	})
}

// Running reports whether a drill is under way.
func (d *Drills) Running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.st.Running
}

// Ask starts or stops a drill and tells how it goes.
func (d *Drills) Ask(q plan.DrillAsk) (plan.DrillStatus, error) {
	d.defaults()
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case q.Start != nil:
		if err := d.check(q.Start); err != nil {
			return plan.DrillStatus{}, err
		}
		d.st = plan.DrillStatus{Drill: q.Start, Running: true, StartedAt: time.Now().UTC(), Doing: "Starting"}
		d.start <- struct{}{}
	case q.Stop && d.stop != nil:
		d.stop()
	}
	out := d.st
	out.Steps = slices.Clone(d.st.Steps)
	return out, nil
}

// check refuses a drill that cannot tell anything or could do harm.
func (d *Drills) check(q *plan.Drill) error {
	if d.st.Running {
		return fmt.Errorf("a drill of %s/%s is going on", d.st.Drill.Project, d.st.Drill.Service)
	}
	if d.Busy != nil {
		if why := d.Busy(); why != "" {
			return fmt.Errorf("not now: %s", why)
		}
	}
	s, _, ok := d.find(q)
	switch {
	case !ok || s.Stable == nil:
		return fmt.Errorf("%s/%s does not run", q.Project, q.Service)
	case s.SelfDeploy:
		return errors.New("this is Zyphron itself: it cannot test the server it answers through")
	case s.Candidate != nil:
		return fmt.Errorf("a release of %s is going on", s.Name)
	}
	switch q.Kind {
	case plan.DrillLoad:
		if s.Port == 0 || d.Probe == nil {
			return fmt.Errorf("%s takes no requests", s.Name)
		}
		if q.MaxRate == 0 {
			q.MaxRate = drillRate
		}
		if q.MaxRate < 1 || q.MaxRate > drillMostRate {
			return fmt.Errorf("the rate must be 1 to %d requests a second", drillMostRate)
		}
		if q.Path == "" {
			q.Path = healthPath(s)
		}
		if !strings.HasPrefix(q.Path, "/") || strings.ContainsAny(q.Path, " \r\n\t") {
			return errors.New("the path must start with / and hold no spaces")
		}
	case plan.DrillKill, plan.DrillHang:
		if _, ok := d.RT.(signaler); !ok {
			return errors.New("this agent cannot stop a copy that way")
		}
		if q.Kind == plan.DrillHang && s.Port == 0 {
			return fmt.Errorf("%s takes no requests, so nobody could tell that it hangs", s.Name)
		}
		if q.Kind == plan.DrillHang && d.NoCare {
			return errors.New("this agent restarts no app (--care=false), so nothing would end the hang")
		}
		if q.Kind == plan.DrillHang && s.NoHeal {
			return fmt.Errorf("Zyphron may not restart %s, so nothing would end the hang", s.Name) //nolint:staticcheck // a name
		}
		if s.ReplicaCount() == 1 && !q.Anyway {
			return fmt.Errorf("only one copy of %s runs: its visitors would get errors until it is back. Add a copy first, or say that you want it anyway", s.Name)
		}
	default:
		return errors.New("a drill is load, kill or hang")
	}
	return nil
}

func healthPath(s plan.Service) string {
	if s.HealthPath != "" {
		return s.HealthPath
	}
	return "/"
}

// find is the service as it runs now, and an address visitors reach it at.
func (d *Drills) find(q *plan.Drill) (plan.Service, string, bool) {
	p := d.Plan()
	if p == nil {
		return plan.Service{}, "", false
	}
	i := slices.IndexFunc(p.Services, func(s plan.Service) bool { return s.Project == q.Project && s.Name == q.Service })
	if i < 0 {
		return plan.Service{}, "", false
	}
	s := p.Services[i]
	for _, r := range p.Routes {
		if len(r.Upstreams) != 1 || r.Upstreams[0].Service != s.ID() {
			continue
		}
		for _, h := range r.Hosts {
			if !strings.Contains(h, "*") {
				return s, h, true
			}
		}
	}
	return s, "", true
}

// Run does the drills that are asked for until ctx ends.
func (d *Drills) Run(ctx context.Context) {
	d.defaults()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.start:
		}
		d.mu.Lock()
		q := *d.st.Drill
		dctx, cancel := context.WithCancel(ctx)
		d.stop = cancel
		began := d.st.StartedAt
		d.mu.Unlock()
		s, host, _ := d.find(&q)
		d.tell(s.ID(), KindDrillStarted, map[string]string{
			plan.DrillLoad: fmt.Sprintf("you started a load test of %s: up to %d requests a second for %s", s.Name, q.MaxRate, q.Path),
			plan.DrillKill: fmt.Sprintf("you had one copy of %s ended to see what happens", s.Name),
			plan.DrillHang: fmt.Sprintf("you had one copy of %s frozen to see what happens", s.Name),
		}[q.Kind], nil)
		var good bool
		var result string
		nums := map[string]float64{}
		if q.Kind == plan.DrillLoad {
			good, result = d.load(dctx, q, s, nums)
		} else {
			good, result = d.lose(dctx, q, s, host, nums)
		}
		cancel()
		nums["seconds"] = time.Since(began).Seconds()
		d.mu.Lock()
		d.stop = nil
		d.st.Running, d.st.Doing, d.st.EndedAt, d.st.Result, d.st.Good = false, "", time.Now().UTC(), result, good
		d.mu.Unlock()
		d.tell(s.ID(), KindDrillDone, result, nums)
	}
}

func (d *Drills) tell(service, kind, msg string, nums map[string]float64) {
	now := time.Now().UTC()
	d.Log.Info("drill", "service", service, "kind", kind, "message", msg)
	d.Put([]release.Event{{ID: fmt.Sprintf("%s-%s-%d", kind, service, now.UnixNano()), Service: service, Kind: kind, Message: msg, Numbers: nums, At: now}})
}

func (d *Drills) doing(what string) {
	d.mu.Lock()
	d.st.Doing = what
	d.mu.Unlock()
}

// ---- load ----

// answers collects what one step of a load drill got back.
type answers struct {
	mu     sync.Mutex
	took   []time.Duration
	failed int
	why    string // the last failure
}

func (a *answers) add(took time.Duration, code int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.took = append(a.took, took)
	switch {
	case err != nil:
		a.failed++
		a.why = "no answer in time"
	case code >= 500 || code == http.StatusTooManyRequests:
		a.failed++
		a.why = fmt.Sprintf("status %d", code)
	}
}

func (a *answers) sum() (n, failed int, p95 time.Duration, why string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n = len(a.took); n == 0 {
		return 0, 0, 0, ""
	}
	t := slices.Sorted(slices.Values(a.took))
	return n, a.failed, t[min(n*95/100, n-1)], a.why
}

// load asks for one page more and more often, spread over the copies, until
// something gives or the most is reached.
func (d *Drills) load(ctx context.Context, q plan.Drill, s plan.Service, nums map[string]float64) (bool, string) {
	var usual time.Duration
	best, flying := 0, make(chan struct{}, drillFlying)
	for rate := min(5, q.MaxRate); ; rate = min(rate*2, q.MaxRate) {
		d.doing(fmt.Sprintf("%d requests a second", rate))
		step, trouble := d.at(ctx, q, s, rate, usual, flying)
		d.mu.Lock()
		d.st.Steps = append(d.st.Steps, step)
		d.mu.Unlock()
		if ctx.Err() != nil {
			trouble = "it was stopped"
		}
		if usual == 0 {
			usual = time.Duration(step.P95MS * float64(time.Millisecond))
		}
		if step.Held {
			best = rate
			nums["rate"], nums["p95_ms"] = float64(rate), step.P95MS
		}
		if trouble == "" && rate < q.MaxRate {
			continue
		}
		copies := plural(s.ReplicaCount(), "copy", "copies")
		switch {
		case trouble == "":
			return true, fmt.Sprintf("with %s, %s held %d requests a second for %s, 95%% answered within %.0f ms. That is the most this test tried", copies, s.Name, best, q.Path, step.P95MS)
		case best == 0:
			return false, fmt.Sprintf("the load test of %s ended at its first step, %d requests a second for %s with %s: %s", s.Name, rate, q.Path, copies, trouble)
		default:
			return true, fmt.Sprintf("with %s, %s held %d requests a second for %s. At %d the test ended: %s", copies, s.Name, best, q.Path, rate, trouble)
		}
	}
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "one " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// at asks rate times a second for one step. trouble says why it ended early.
func (d *Drills) at(ctx context.Context, q plan.Drill, s plan.Service, rate int, usual time.Duration, flying chan struct{}) (step plan.DrillStep, trouble string) {
	got := &answers{}
	var wg sync.WaitGroup
	ups := release.Upstreams(s, s.Stable.ReleaseID)
	began := time.Now()
	send, look := time.NewTicker(time.Second/time.Duration(rate)), time.NewTicker(max(d.Step/16, 10*time.Millisecond))
	defer send.Stop()
	defer look.Stop()
	end := time.NewTimer(d.Step)
	defer end.Stop()
	limit := max(drillSlow, 5*usual)
	judge := func() string {
		n, failed, p95, why := got.sum()
		switch {
		case n >= drillFew && float64(failed) > drillFailing*float64(n):
			return fmt.Sprintf("%.0f%% of the requests failed (%s)", 100*float64(failed)/float64(n), why)
		case n >= drillFew && p95 > limit:
			return fmt.Sprintf("answers took too long: 95%% within %s", p95.Round(10*time.Millisecond))
		}
		return ""
	}
	for n := 0; trouble == "" && ctx.Err() == nil; {
		select {
		case <-ctx.Done():
		case <-end.C:
			end.Reset(time.Hour)
			if trouble = d.disturbs(s, began); trouble == "" {
				wg.Wait()
				trouble = judge()
				step.Held = trouble == "" && ctx.Err() == nil
			}
			step.Rate = rate
			var p95 time.Duration
			step.Requests, step.Failed, p95, _ = got.sum()
			step.P95MS = float64(p95.Microseconds()) / 1000
			return step, trouble
		case <-look.C:
			if trouble = d.disturbs(s, began); trouble == "" {
				trouble = judge()
			}
		case <-send.C:
			select {
			case flying <- struct{}{}:
			default:
				trouble = fmt.Sprintf("answers came slower than requests: %d were waiting", drillFlying)
				continue
			}
			up := ups[n%len(ups)]
			n++
			wg.Go(func() {
				defer func() { <-flying }()
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				at := time.Now()
				code, err := d.Probe.Probe(rctx, up, q.Path)
				if ctx.Err() == nil {
					got.add(time.Since(at), code, err)
				}
			})
		}
	}
	wg.Wait()
	step.Rate = rate
	var p95 time.Duration
	step.Requests, step.Failed, p95, _ = got.sum()
	step.P95MS = float64(p95.Microseconds()) / 1000
	return step, trouble
}

// disturbs says what suffers besides the service itself, if anything.
func (d *Drills) disturbs(s plan.Service, since time.Time) string {
	if d.Memory != nil {
		if total, free, err := d.Memory(); err == nil && free*100 < total*drillMemory {
			return "the server ran low on memory"
		}
	}
	if d.Pressure != nil {
		if p, err := d.Pressure(); err == nil && p > drillPressure {
			return "the server ran out of CPU for its other work"
		}
	}
	p := d.Plan()
	if d.Stats == nil || p == nil {
		return ""
	}
	for _, o := range p.Services {
		if o.Stable == nil || o.Port == 0 {
			continue
		}
		if o.ID() == s.ID() {
			if o.Candidate != nil {
				return "a release of it began"
			}
		}
		if st := d.Stats.Stats(release.Upstreams(o, o.Stable.ReleaseID), since); st.Requests >= 10 && st.ErrorRate > drillFailing {
			return fmt.Sprintf("visitors of %s got errors", o.Name)
		}
	}
	return ""
}

// ---- losing a copy ----

// lose ends or freezes the last copy, asks for the page as a visitor all the
// while, and measures how long that copy is away.
func (d *Drills) lose(ctx context.Context, q plan.Drill, s plan.Service, host string, nums map[string]float64) (bool, string) {
	names := release.Upstreams(s, s.Stable.ReleaseID)
	up := names[len(names)-1]
	name := up[:strings.LastIndex(up, ":")]
	id, err := d.running(ctx, name)
	if err != nil {
		return false, fmt.Sprintf("the drill of %s did not start: %v", s.Name, err)
	}
	if id == "" || !d.ready(ctx, s, name, up) {
		return false, fmt.Sprintf("the drill of %s did not start: %s does not answer as it is", s.Name, name)
	}
	v := d.visitors(ctx, host, healthPath(s))
	defer v.end()

	sig := d.RT.(signaler)
	did, signal := "ended", "KILL"
	if q.Kind == plan.DrillHang {
		did, signal = "frozen", "STOP"
		// Whatever happens, no copy stays frozen because of a drill.
		defer func() {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if now, err := d.running(cctx, name); err == nil && now == id {
				if err := sig.Signal(cctx, id, "CONT"); err != nil {
					d.Log.Error("wake the frozen copy", "container", name, "err", err)
				}
			}
		}()
	}
	if err := sig.Signal(ctx, id, signal); err != nil {
		return false, fmt.Sprintf("the drill of %s did not start: %v", s.Name, err)
	}
	gone := time.Now()
	d.doing(fmt.Sprintf("%s was %s; waiting until it answers again", name, did))
	if q.Kind == plan.DrillHang && d.ready(ctx, s, name, up) && ctx.Err() == nil {
		return false, fmt.Sprintf("the main process of %s was frozen and it still answers: another process in its container serves, so this drill says nothing. Start the app itself as the container's command", name)
	}
	back := false
	for oks := 0; oks < 2; {
		select {
		case <-ctx.Done():
			return false, fmt.Sprintf("the drill of %s was stopped before %s was back", s.Name, name)
		case <-time.After(d.Pause):
		}
		if time.Since(gone) > d.Wait {
			break
		}
		if p := d.Plan(); p != nil && slices.ContainsFunc(p.Services, func(x plan.Service) bool { return x.ID() == s.ID() && x.Candidate != nil }) {
			return false, fmt.Sprintf("the drill of %s was ended early: a release of it began", s.Name)
		}
		if d.ready(ctx, s, name, up) {
			oks++
			back = oks == 2
		} else {
			oks = 0
		}
	}
	took := time.Since(gone)
	asked, failed := v.end()
	nums["asked"], nums["failed"] = float64(asked), float64(failed)
	seen := "what visitors saw was not measured: no address of its own answers a trusted request from here"
	switch {
	case asked > 0 && failed == 0:
		seen = fmt.Sprintf("visitors noticed nothing: all %d requests meanwhile were answered", asked)
	case asked > 0:
		seen = fmt.Sprintf("%d of %d requests meanwhile failed", failed, asked)
	}
	if !back {
		return false, fmt.Sprintf("%s was %s and did not come back within %s; %s. Look at its logs", name, did, d.Wait, seen)
	}
	nums["recovery_seconds"] = took.Seconds()
	return failed == 0 || s.ReplicaCount() == 1, fmt.Sprintf("%s was %s and answered again after %s; %s", name, did, took.Round(time.Second), seen)
}

func (d *Drills) running(ctx context.Context, name string) (string, error) {
	cs, err := d.RT.List(ctx)
	if err != nil {
		return "", err
	}
	for _, o := range cs {
		if o.Name == name && o.Running {
			return o.ID, nil
		}
	}
	return "", nil
}

func (d *Drills) ready(ctx context.Context, s plan.Service, name, up string) bool {
	if id, err := d.running(ctx, name); err != nil || id == "" {
		return false
	}
	if s.Port == 0 || d.Probe == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	code, err := d.Probe.Probe(ctx, up, healthPath(s))
	return err == nil && code > 0 && code < 500
}

// visits asks for a page five times a second.
type visits struct {
	stop          context.CancelFunc
	wg            sync.WaitGroup
	mu            sync.Mutex
	asked, failed int
}

func (v *visits) end() (asked, failed int) {
	v.stop()
	v.wg.Wait()
	return v.asked, v.failed
}

func (d *Drills) visitors(ctx context.Context, host, path string) *visits {
	ctx, cancel := context.WithCancel(ctx)
	v := &visits{stop: cancel}
	one := func() (bool, bool) {
		vctx, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		code, err := d.Visit(vctx, host, path)
		return err == nil && code < 500, ctx.Err() == nil
	}
	if d.Visit == nil || host == "" {
		return v
	}
	if ok, _ := one(); !ok {
		return v // it fails already, or cannot be asked from here
	}
	v.wg.Go(func() {
		t := time.NewTicker(d.Pause * 2 / 5)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				v.wg.Go(func() {
					ok, counts := one()
					if !counts {
						return
					}
					v.mu.Lock()
					defer v.mu.Unlock()
					v.asked++
					if !ok {
						v.failed++
					}
				})
			}
		}
	})
	return v
}

// Visitor asks Caddy on this machine for a page of any host, the way a browser
// would: a certificate that is not trusted is a failure.
func Visitor(addr string, https bool) func(ctx context.Context, host, path string) (int, error) {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	c := &http.Client{
		Transport:     &http.Transport{DialContext: dial, MaxIdleConnsPerHost: 8, IdleConnTimeout: 30 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	scheme := "http://"
	if https {
		scheme = "https://"
	}
	return func(ctx context.Context, host, path string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+host+path, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("User-Agent", "Zyphron-drill")
		resp, err := c.Do(req)
		if err != nil {
			return 0, err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
}
