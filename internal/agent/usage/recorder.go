package usage

import (
	"context"
	"log/slog"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Every is how often the counters are read; a minute is one point.
const Every = 10 * time.Second

// nameKept is how long requests to a container that is gone still count for its
// service: its last access log lines come after it.
const nameKept = 10 * time.Minute

// Recorder adds readings up to one point per subject and minute.
type Recorder struct {
	Root  string // "" for the real /proc and /sys
	List  func(ctx context.Context) ([]runtime.Observed, error)
	Paths []string // filesystems; the fullest is the host's disk

	mu      sync.Mutex
	names   map[string]named // container -> its subject
	prev    map[string]counters
	host    *counters
	last    time.Time // of the readings
	minute  time.Time
	covered float64 // seconds of the minute the readings cover
	partial bool    // it began before this recorder did
	acc     map[string]*sum
}

type named struct {
	subject string
	seen    time.Time
}

// sum is a minute of one subject so far.
type sum struct {
	p        plan.MetricPoint
	cpu      float64 // seconds
	mem      float64
	readings int
}

func (r *Recorder) of(subject string) *sum {
	if r.acc == nil {
		r.acc = map[string]*sum{}
	}
	s := r.acc[subject]
	if s == nil {
		s = &sum{p: plan.MetricPoint{Subject: subject}}
		r.acc[subject] = s
	}
	return s
}

// Request counts a proxied request for the service whose container answered.
func (r *Recorder) Request(s metrics.Sample) {
	name, _, err := net.SplitHostPort(s.Upstream)
	if err != nil {
		name = s.Upstream
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	subject := r.names[name].subject
	if subject == "" {
		return // Zyphron's own server, or a container that never was
	}
	t := r.of(subject)
	t.p.Requests++
	if s.Status >= 500 {
		t.p.Errors++
	}
	if s.Stream {
		return // open for as long as the visitor stayed
	}
	b := plan.LatencyBucket(s.Duration)
	for len(t.p.Latency) <= b {
		t.p.Latency = append(t.p.Latency, 0)
	}
	t.p.Latency[b]++
}

// SubjectOf is what o's numbers are kept under, "" for a job's container.
func SubjectOf(o runtime.Observed) string {
	if o.Labels[runtime.LabelRelease] != "" && o.Labels[runtime.LabelService] != "" {
		return plan.ServiceSubject(o.Labels[runtime.LabelService])
	}
	if o.Labels[runtime.LabelJob] != "" {
		return "" // tests and cron jobs come and go under names of their own
	}
	return plan.ContainerSubject(o.Name)
}

// Read takes the counters at now. When a minute is over it returns its points.
func (r *Recorder) Read(ctx context.Context, now time.Time) []plan.MetricPoint {
	cs, err := r.List(ctx)
	f := fsys{r.Root}
	type reading struct {
		id, subject string
		counters
	}
	var rs []reading
	for _, o := range cs {
		if subject := SubjectOf(o); o.Running && subject != "" {
			if c, ok := f.container(o.ID); ok {
				rs = append(rs, reading{o.ID, subject, c})
			}
		}
	}
	host, hostOK := f.host()

	r.mu.Lock()
	defer r.mu.Unlock()
	var out []plan.MetricPoint
	m := now.Truncate(time.Minute)
	if !r.minute.Equal(m) {
		if !r.minute.IsZero() {
			out = r.close(false)
		}
		r.partial = r.minute.IsZero() && now.After(m)
		r.minute = m
	}
	if err == nil {
		if r.names == nil {
			r.names = map[string]named{}
		}
		for _, o := range cs {
			if s := SubjectOf(o); s != "" {
				r.names[o.Name] = named{s, now}
			}
		}
		for n, v := range r.names {
			if now.Sub(v.seen) > nameKept {
				delete(r.names, n)
			}
		}
	}
	took := now.Sub(r.last).Seconds()
	first := r.last.IsZero() || took <= 0 || took > 5*time.Minute.Seconds() // or the machine slept
	r.last = now
	if !first {
		r.covered += took
	}

	next := map[string]counters{}
	type level struct {
		cpu    float64
		mem    int64
		copies int
	}
	now10 := map[string]*level{}
	for _, c := range rs {
		next[c.id] = c.counters
		s, l := r.of(c.subject), now10[c.subject]
		if l == nil {
			l = &level{}
			now10[c.subject] = l
		}
		l.mem += c.mem
		l.copies++
		s.p.MemLimit = c.memLimit
		was, seen := r.prev[c.id]
		if first {
			continue
		}
		if seen && (c.cpu < was.cpu || !os.SameFile(c.dir, was.dir)) {
			s.p.Restarts++
			was = counters{}
		}
		l.cpu += s.add(c.counters, was) / took
	}
	for subject, l := range now10 {
		s := r.of(subject)
		s.level(l.cpu, l.mem)
		s.p.Copies = max(s.p.Copies, l.copies)
	}
	if err == nil {
		r.prev = next
	}
	if hostOK {
		s := r.of(plan.SubjectHost)
		cpu := 0.0
		if !first && r.host != nil && host.cpu >= r.host.cpu {
			cpu = s.add(host, *r.host) / took
		}
		s.level(cpu, host.mem)
		s.p.MemLimit = host.memLimit
		h := resources.ProcHost{Root: r.Root}
		if v, err := h.CPUPressure(); err == nil {
			s.p.Pressure = math.Max(s.p.Pressure, v)
		}
		s.p.DiskUsed, s.p.DiskTotal = 0, 0
		for _, p := range r.Paths {
			free, total, err := h.DiskFree(p)
			if used := int64(total - min(free, total)); err == nil && total > 0 && //nolint:gosec // bytes of a disk
				(s.p.DiskTotal == 0 || float64(used)/float64(total) > float64(s.p.DiskUsed)/float64(s.p.DiskTotal)) {
				s.p.DiskUsed, s.p.DiskTotal = used, int64(total) //nolint:gosec // bytes of a disk
			}
		}
		r.host = &host
	}
	return out
}

// add takes what c counted since was, and returns the CPU seconds.
func (s *sum) add(c, was counters) float64 {
	cpu := math.Max(c.cpu-was.cpu, 0)
	s.cpu += cpu
	s.p.Throttled += math.Max(c.throttled-was.throttled, 0)
	s.p.NetRx += max(c.rx-was.rx, 0)
	s.p.NetTx += max(c.tx-was.tx, 0)
	s.p.DiskRead += max(c.rd-was.rd, 0)
	s.p.DiskWrite += max(c.wr-was.wr, 0)
	s.p.OOM += int(max(c.oom-was.oom, 0))
	return cpu
}

func (s *sum) level(cpu float64, mem int64) {
	s.readings++
	s.mem += float64(mem)
	s.p.CPUMax = math.Max(s.p.CPUMax, cpu)
	s.p.MemMax = max(s.p.MemMax, mem)
}

// close ends the minute. What a restart of the agent cuts in two is told by the
// one that stops (stopping); the one that starts adds its counts to its first
// whole minute, as a minute is stored once. No request goes uncounted.
func (r *Recorder) close(stopping bool) []plan.MetricPoint {
	acc, covered := r.acc, r.covered
	r.acc, r.covered = nil, 0
	if !stopping && (r.partial || covered < 20) || covered <= 0 {
		for subject, s := range acc {
			if p := s.p; p.Requests+p.Restarts+p.OOM > 0 {
				r.of(subject).p = plan.MetricPoint{Subject: subject, Requests: p.Requests, Errors: p.Errors, Latency: p.Latency, Restarts: p.Restarts, OOM: p.OOM}
			}
		}
		return nil
	}
	var out []plan.MetricPoint
	for _, s := range acc {
		p := s.p
		p.At = r.minute.UTC()
		p.CPU = s.cpu / covered
		if s.readings > 0 {
			p.Mem = int64(s.mem / float64(s.readings))
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b plan.MetricPoint) int { return strings.Compare(a.Subject, b.Subject) })
	return out
}

// Run records until ctx ends, handing every minute to put.
func (r *Recorder) Run(ctx context.Context, put func([]plan.MetricPoint) error, log *slog.Logger) {
	t := time.NewTicker(Every)
	defer t.Stop()
	keep := func(ps []plan.MetricPoint) {
		if len(ps) > 0 {
			if err := put(ps); err != nil {
				log.Error("keep metrics", "err", err)
			}
		}
	}
	for {
		keep(r.Read(ctx, time.Now()))
		select {
		case <-ctx.Done():
			r.mu.Lock()
			ps := r.close(true)
			r.mu.Unlock()
			keep(ps)
			return
		case <-t.C:
		}
	}
}
