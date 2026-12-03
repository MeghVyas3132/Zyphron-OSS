package metrics

import (
	"math"
	"slices"
	"sync"
	"time"
)

// maxPerUpstream bounds memory for very busy upstreams; the oldest samples go first.
const maxPerUpstream = 200_000

// Stats summarise requests to a set of upstreams (one version's replicas).
type Stats struct {
	Requests  int
	Errors5xx int
	ErrorRate float64       // Errors5xx / Requests, 0 with no requests
	P95       time.Duration // nearest-rank 95th percentile, 0 with no requests
}

// Window keeps recent samples per upstream. It is safe for concurrent use.
type Window struct {
	mu     sync.Mutex
	maxAge time.Duration
	by     map[string][]Sample
	now    func() time.Time
}

// NewWindow keeps samples for maxAge.
func NewWindow(maxAge time.Duration) *Window {
	return &Window{maxAge: maxAge, by: map[string][]Sample{}, now: time.Now}
}

// Add records a sample, dropping samples older than the window.
func (w *Window) Add(s Sample) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s.At.Before(w.now().Add(-w.maxAge)) {
		return // already outside the window (lines can arrive out of order)
	}
	list := append(w.by[s.Upstream], s)
	if len(list) > maxPerUpstream {
		list = list[len(list)-maxPerUpstream:]
	}
	w.by[s.Upstream] = w.prune(list)
}

func (w *Window) prune(list []Sample) []Sample {
	cut := w.now().Add(-w.maxAge)
	i := 0
	for i < len(list) && list[i].At.Before(cut) {
		i++
	}
	if i == 0 {
		return list
	}
	return slices.Clone(list[i:])
}

// Stats aggregates the samples of upstreams at or after since (and inside the
// window).
func (w *Window) Stats(upstreams []string, since time.Time) Stats {
	w.mu.Lock()
	if cut := w.now().Add(-w.maxAge); since.Before(cut) {
		since = cut
	}
	var durs []time.Duration
	st := Stats{}
	for _, u := range upstreams {
		list := w.prune(w.by[u])
		w.by[u] = list
		for _, s := range list {
			if s.At.Before(since) {
				continue
			}
			st.Requests++
			if s.Status >= 500 {
				st.Errors5xx++
			}
			durs = append(durs, s.Duration)
		}
	}
	w.mu.Unlock()
	if st.Requests == 0 {
		return st
	}
	st.ErrorRate = float64(st.Errors5xx) / float64(st.Requests)
	slices.Sort(durs)
	st.P95 = durs[int(math.Ceil(0.95*float64(len(durs))))-1]
	return st
}
