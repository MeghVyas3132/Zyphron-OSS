package agent

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// warming keeps visitors from a copy that cannot take them while another copy of
// its version can: one that joins or has restarted, until it answers, and one
// that stopped answering, until it does again. Restarting it is the
// caretaker's work; this only spares visitors the wait.
type warming struct {
	rt    runtime.Runtime
	probe release.Prober // nil: container health only
	now   func() time.Time
	seen  map[string]*warmth // by container id
}

type warmth struct {
	ready bool // gets visitors
	at    time.Time
	asked time.Time // last
	turns int       // answers in a row that say the opposite
}

const (
	warmEvery = 2 * time.Second // a copy is asked at most this often
	warmTurns = 2               // answers in a row before a copy that served is out, or back in
)

// leaveOut removes from running the copies that should get no visitors.
func (w *warming) leaveOut(ctx context.Context, services map[string]plan.Service, obs []runtime.Observed, running map[string]bool) {
	if w.now == nil {
		w.now = time.Now
	}
	if w.seen == nil {
		w.seen = map[string]*warmth{}
	}
	versions, there := map[string][]runtime.Observed{}, map[string]bool{}
	for _, o := range obs {
		if running[o.Name] {
			there[o.ID] = true
			key := o.Labels[LabelService] + " " + o.Labels[LabelRelease]
			versions[key] = append(versions[key], o)
		}
	}
	for id := range w.seen {
		if !there[id] {
			delete(w.seen, id) // stopped: it warms up again
		}
	}
	for _, vs := range versions {
		s, ok := services[vs[0].Labels[LabelService]]
		if !ok || s.Port == 0 {
			continue
		}
		if len(vs) == 1 {
			// Nobody else can answer; and it is no newcomer once others join it.
			w.seen[vs[0].ID] = &warmth{ready: true, at: w.now()}
			continue
		}
		var wg sync.WaitGroup
		for _, o := range vs { // together: a copy that hangs takes two seconds to say so
			c := w.seen[o.ID]
			if c == nil {
				c = &warmth{}
				w.seen[o.ID] = c
			}
			wg.Go(func() { w.look(ctx, s, o, c) })
		}
		wg.Wait()
		var cold, lost []string
		for _, o := range vs {
			switch c := w.seen[o.ID]; {
			case c.ready:
			case c.at.IsZero():
				cold = append(cold, o.Name)
			default:
				lost = append(lost, o.Name)
			}
		}
		// Copies that slow down under load must not push it onto ever fewer.
		lost = lost[:min(len(lost), len(vs)/2)]
		if out := slices.Concat(cold, lost); len(out) < len(vs) {
			for _, name := range out {
				running[name] = false
			}
		}
	}
}

// look asks the copy how it is, if it is time to, and draws the conclusion.
func (w *warming) look(ctx context.Context, s plan.Service, o runtime.Observed, c *warmth) {
	now := w.now()
	if up, ok := upFor(o.Status); ok && c.ready && now.Add(-up).After(c.at.Add(time.Second)) {
		*c = warmth{} // it restarted since: as good as new
	}
	joining := c.at.IsZero()
	// While a release goes on its failures are what it is judged by.
	if !joining && (s.Candidate != nil || now.Sub(c.asked) < warmEvery) {
		return
	}
	c.asked = now
	ok := w.check(ctx, s, o)
	if ctx.Err() != nil || ok == c.ready {
		c.turns = 0
		return
	}
	if c.turns++; joining || c.turns >= warmTurns {
		c.ready, c.at, c.turns = ok, now, 0
	}
}

// upFor reads how long a container runs from Docker's "Up 5 seconds", as long as
// that is told in seconds.
func upFor(status string) (time.Duration, bool) {
	f := strings.Fields(status)
	if len(f) < 3 || f[0] != "Up" {
		return 0, false
	}
	if strings.HasPrefix(status, "Up Less than a second") {
		return 0, true
	}
	n, err := strconv.Atoi(f[1])
	return time.Duration(n) * time.Second, err == nil && strings.HasPrefix(f[2], "second")
}

func (w *warming) check(ctx context.Context, s plan.Service, o runtime.Observed) bool {
	if ok, err := w.rt.Healthy(ctx, o.ID); err != nil || !ok {
		return false
	}
	if w.probe == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	code, err := w.probe.Probe(ctx, fmt.Sprintf("%s:%d", o.Name, s.Port), healthPath(s))
	return err == nil && code > 0 && code < 500
}
