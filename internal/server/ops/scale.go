package ops

import (
	"fmt"
	"math"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Feed kinds of the autoscaler.
const (
	KindScaleUp    = "scale.up"
	KindScaleDown  = "scale.down"
	KindOverloaded = "incident.overloaded" // an app uses all the CPU it may, and cannot grow
)

// The scaling rules. CPU is what they look at: an app that waits for its
// database gets no faster with more copies.
const (
	scaleUpAt   = 0.7 // of a copy's CPU limit, two minutes running
	scaleTo     = 0.5 // what each copy should be left with
	scaleDownAt = 0.5 // of one copy fewer, for quietFor
	fullAt      = 0.9 // for quietFor, without being able to grow: an incident
	quietFor    = 10 * time.Minute
	quietPoints = 8 // minutes that must be known of those ten
)

// Load is what the rules know about a service.
type Load struct {
	Copies, Min, Max int
	CPUs             float64            // limit of one copy
	Minutes          []plan.MetricPoint // the last ones, oldest first
	Changed          time.Time          // when Copies last changed
	Now              time.Time
}

// demand is the CPU the service wants in a minute, in cores. While its limit
// holds it back it wants at least all it may have.
func (l Load) demand(p plan.MetricPoint) float64 {
	n := float64(max(p.Copies, 1))
	if p.Throttled >= 15*n {
		return math.Max(p.CPU, n*l.CPUs)
	}
	return p.CPU
}

// busy is the share of its copies' CPU limits it wants.
func (l Load) busy(p plan.MetricPoint) float64 {
	return l.demand(p) / (float64(max(p.Copies, 1)) * l.CPUs)
}

// since returns the minutes that began at t or later.
func (l Load) since(t time.Time) []plan.MetricPoint {
	for i, p := range l.Minutes {
		if !p.At.Before(t) {
			return l.Minutes[i:]
		}
	}
	return nil
}

// Want is how many copies there should be, and why when that is a change. It
// may be more than Max: the caller says what is possible.
func (l Load) Want() (int, string) {
	if l.CPUs <= 0 {
		return l.Copies, ""
	}
	// Minutes from before the last change, or in it, say nothing about now.
	last := l.since(l.Now.Add(-4 * time.Minute))
	settled := l.since(l.Changed.Add(time.Minute))
	if len(settled) < len(last) {
		last = settled
	}
	if n := len(last); n >= 2 && l.busy(last[n-1]) >= scaleUpAt && l.busy(last[n-2]) >= scaleUpAt {
		want := math.Max(l.demand(last[n-1]), l.demand(last[n-2]))
		to := min(max(int(math.Ceil(want/(scaleTo*l.CPUs))), l.Copies+1), 2*l.Copies)
		return to, fmt.Sprintf("each copy used %.0f%% of its CPU for two minutes", 100*math.Min(l.busy(last[n-1]), l.busy(last[n-2])))
	}
	if l.Copies > l.Min && l.Now.Sub(l.Changed) >= quietFor {
		quiet := l.since(l.Now.Add(-quietFor))
		most := 0.0
		for _, p := range quiet {
			most = math.Max(most, l.demand(p))
		}
		if share := most / (float64(l.Copies-1) * l.CPUs); len(quiet) >= quietPoints && share < scaleDownAt {
			return l.Copies - 1, fmt.Sprintf("one copy fewer would have used at most %.0f%% of its CPU for ten minutes", 100*share)
		}
	}
	return l.Copies, ""
}

// Full reports whether every copy used up its CPU for the last ten minutes.
func (l Load) Full() bool {
	ps := l.since(l.Now.Add(-quietFor))
	for _, p := range ps {
		if l.busy(p) < fullAt {
			return false
		}
	}
	return len(ps) >= quietPoints
}

// Eased reports whether the last three known minutes had room again.
func (l Load) Eased() bool {
	ps := l.since(l.Now.Add(-5 * time.Minute))
	if len(ps) < 3 {
		return len(l.Minutes) == 0 // it does not run any more
	}
	for _, p := range ps[len(ps)-3:] {
		if l.busy(p) >= scaleUpAt {
			return false
		}
	}
	return true
}
