package metrics

import (
	"math"
	"slices"
	"sync"
	"time"
)

// maxPerUpstream bounds memory for very busy upstreams (24 bytes a request);
// the oldest samples go first.
const maxPerUpstream = 200_000

// Stats summarise requests to a set of upstreams (one version's replicas).
type Stats struct {
	Requests  int
	Errors5xx int
	ErrorRate float64       // Errors5xx / Requests, 0 with no requests
	P95       time.Duration // nearest-rank 95th percentile, 0 with no requests; streams have no part in it
}

// point is a sample as kept: the upstream is the map's key.
type point struct {
	at     int64         // Unix nanoseconds
	took   time.Duration // negative: a stream
	failed bool          // 5xx
}

// series is one upstream's samples, oldest first (nearly: log lines can swap).
type series struct {
	points []point
	tidyAt int // length at which expired points are next looked for
}

// Window keeps recent samples per upstream. It is safe for concurrent use.
type Window struct {
	mu     sync.Mutex
	maxAge time.Duration
	by     map[string]*series
	swept  time.Time // when idle upstreams were last removed
	now    func() time.Time
}

// NewWindow keeps samples for maxAge.
func NewWindow(maxAge time.Duration) *Window {
	return &Window{maxAge: maxAge, by: map[string]*series{}, now: time.Now}
}

// Add records a sample.
func (w *Window) Add(s Sample) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	cut := now.Add(-w.maxAge)
	if s.At.Before(cut) {
		return // already outside the window (lines can arrive out of order)
	}
	l := w.by[s.Upstream]
	if l == nil {
		l = &series{tidyAt: 1024}
		w.by[s.Upstream] = l
	}
	p := point{at: s.At.UnixNano(), took: s.Duration, failed: s.Status >= 500}
	if s.Stream {
		p.took = -1
	}
	l.points = append(l.points, p)
	if len(l.points) >= l.tidyAt {
		l.tidy(cut)
	}
	if now.Sub(w.swept) >= time.Minute {
		w.sweep(now, cut)
	}
}

// tidy drops expired points, and the oldest above the cap. It copies what is
// left, so it runs again only after a quarter more has come in: each request
// pays for a few points, not for the whole history.
func (l *series) tidy(cut time.Time) {
	i := max(l.expired(cut), len(l.points)-maxPerUpstream)
	keep := len(l.points) - i
	l.tidyAt = max(1024, keep+keep/4)
	l.points = append(make([]point, 0, l.tidyAt), l.points[i:]...)
}

// expired counts the leading points before cut.
func (l *series) expired(cut time.Time) int {
	at := cut.UnixNano()
	if i := slices.IndexFunc(l.points, func(p point) bool { return p.at >= at }); i >= 0 {
		return i
	}
	return len(l.points)
}

// sweep forgets upstreams without a sample left: every release's containers
// have names of their own, and nothing asks for the old ones again.
func (w *Window) sweep(now, cut time.Time) {
	w.swept = now
	for name, l := range w.by {
		if l.expired(cut) == len(l.points) {
			delete(w.by, name)
		}
	}
}

// Stats aggregates the samples of upstreams at or after since (and inside the
// window).
func (w *Window) Stats(upstreams []string, since time.Time) Stats {
	w.mu.Lock()
	if cut := w.now().Add(-w.maxAge); since.Before(cut) {
		since = cut
	}
	from := since.UnixNano()
	var durs []time.Duration
	st := Stats{}
	for _, u := range upstreams {
		l := w.by[u]
		if l == nil {
			continue
		}
		for _, p := range l.points {
			if p.at < from {
				continue
			}
			st.Requests++
			if p.failed {
				st.Errors5xx++
			}
			if p.took >= 0 {
				durs = append(durs, p.took)
			}
		}
	}
	w.mu.Unlock()
	if st.Requests == 0 {
		return st
	}
	st.ErrorRate = float64(st.Errors5xx) / float64(st.Requests)
	if len(durs) > 0 {
		slices.Sort(durs)
		st.P95 = durs[int(math.Ceil(0.95*float64(len(durs))))-1]
	}
	return st
}
