package ops

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// A service's objective (SLO) is the share of requests it promises to answer
// without a server error. What it may fail is its error budget. A service
// whose owner set none is measured against DefaultTarget, and nothing it does
// is held back.
const (
	DefaultTarget = 99.5
	MinTarget     = 90.0
	MaxTarget     = 99.99

	// SLOWindow is the time a budget is for.
	SLOWindow = 30 * 24 * time.Hour

	// fewErrors is the smallest budget in requests, and what the long window of
	// a burn needs: on a quiet site one failed request says nothing.
	fewErrors = 10

	// slowBelow is the share of the budget under which releases go in steps.
	slowBelow = 0.25
)

// Feed kinds.
const (
	KindBurn       = "incident.slo_burn"  // the budget goes too fast
	KindHeld       = "release.held"       // a release waits: the budget is spent
	KindOverridden = "release.overridden" // released all the same, with a reason
)

// Count is requests and those answered with a server error.
type Count struct{ Requests, Errors int64 }

func (c Count) rate() float64 {
	if c.Requests == 0 {
		return 0
	}
	return float64(c.Errors) / float64(c.Requests)
}

// Counts are one service's requests over the windows the rules look at.
type Counts struct{ Window, Min5, Min30, Hour, Hour6 Count }

// SLO is how a service does against its objective.
type SLO struct {
	Service  string  `json:"service"`
	Target   float64 `json:"target"` // percent
	Own      bool    `json:"own"`    // set by the owner: a low budget holds releases back
	Days     int     `json:"days"`
	Requests int64   `json:"requests"`
	Errors   int64   `json:"errors"`
	Answered float64 `json:"answered"`     // percent; 100 without requests
	Down     int64   `json:"down_seconds"` // no copy answered, as Zyphron saw it
	Up       float64 `json:"up"`           // percent of the time
	Left     float64 `json:"budget_left"`  // share of the budget, 0 when spent
}

// Target is the objective s is measured against, and whether its owner set it.
func Target(s compile.Service) (float64, bool) {
	if s.SLO > 0 {
		return s.SLO, true
	}
	return DefaultTarget, false
}

// Measure works out service's SLO at now over the window before it. The budget is
// used up by failed requests or by time down, whichever used more of it:
// requests alone would not see a quiet site that was down all night. Nothing from
// before since, when the service was made, counts.
func Measure(service string, target float64, own bool, c Count, incidents []Incident, window time.Duration, since, now time.Time) SLO {
	s := SLO{Service: service, Target: target, Own: own, Days: int(window / (24 * time.Hour)), Requests: c.Requests, Errors: c.Errors, Answered: 100 * (1 - c.rate())}
	down := covered(away(service, nil, incidents, now), later(now.Add(-window), since), now)
	s.Down, s.Up = int64(down.Seconds()), 100*(1-down.Seconds()/window.Seconds())
	may := 1 - target/100
	used := max(float64(c.Errors)/max(may*float64(c.Requests), fewErrors), down.Seconds()/(may*window.Seconds()))
	s.Left = math.Round(1000*max(1-used, 0)) / 1000
	return s
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Pace is how a release may go.
type Pace int

// Paces of a release.
const (
	Free Pace = iota
	Slow      // a share of the visitors at a time
	Wait      // not now
)

// Pace says how a release of the service may go. While the service has a
// problem a release is most likely its fix, so it is never held back.
func (s SLO) Pace(troubled bool) Pace {
	switch {
	case !s.Own || troubled:
		return Free
	case s.Left <= 0:
		return Wait
	case s.Left < slowBelow:
		return Slow
	}
	return Free
}

// Troubled reports whether service has an open problem that a release may fix.
func Troubled(open []compile.StoredEvent, service string) bool {
	return slices.ContainsFunc(open, func(e compile.StoredEvent) bool {
		return e.Service == service && slices.Contains([]string{"incident.service_down", "incident.copy_down", "incident.errors_high", KindBurn, release.KindStableUnhealthy}, e.Kind)
	})
}

// String is the SLO in a sentence.
func (s SLO) String() string {
	var b strings.Builder
	if s.Requests > 0 {
		fmt.Fprintf(&b, "%s%% of %d requests answered in %d days", Percent(s.Answered), s.Requests, s.Days)
	} else {
		fmt.Fprintf(&b, "No requests in %d days", s.Days)
	}
	if s.Down > 0 {
		fmt.Fprintf(&b, ", down for %s", Span(time.Duration(s.Down)*time.Second))
	}
	fmt.Fprintf(&b, ". %.0f%% of its error budget is left (target %s%%", 100*s.Left, Percent(s.Target))
	if s.Errors > 0 && float64(s.Requests)*(1-s.Target/100) < fewErrors {
		fmt.Fprintf(&b, "; with so few requests, %d may fail", fewErrors)
	}
	b.WriteString(")")
	return b.String()
}

// Percent writes a percentage and never rounds up to 100: one failure is not none.
func Percent(p float64) string {
	return strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%.3f", math.Floor(p*1000+1e-6)/1000), "0"), ".")
}

// Burn rules: a budget going this many times too fast over the long window, and
// still over the short one. At 14.4 an hour uses 2% of a month's budget, at 6 six
// hours use 5%.
const (
	burnFast = 14.4
	burnSlow = 6
)

// limit is the failing share at which a burn counts.
func limit(target, times float64) float64 { return min(times*(1-target/100), 0.5) }

// Burn returns the incident to open or close for service, if any.
func Burn(service string, target float64, c Counts, open []compile.StoredEvent, now time.Time) (release.Event, bool) {
	is := slices.ContainsFunc(open, func(e compile.StoredEvent) bool { return e.Service == service && e.Kind == KindBurn })
	e := release.Event{ID: fmt.Sprintf("%s-%s-%d", KindBurn, service, now.UnixNano()), Service: service, Kind: KindBurn, At: now.UTC()}
	if is {
		if c.Min30.rate() >= limit(target, burnSlow)/2 {
			return e, false
		}
		e.Kind += ".resolved"
		e.Message = "requests are answered again as they should be"
		return e, true
	}
	if Troubled(open, service) {
		return e, false // reported already
	}
	over := func(long, short Count, times float64) bool {
		return long.Errors >= fewErrors && long.rate() >= limit(target, times) && short.rate() >= limit(target, times)
	}
	what := func(c Count, in string) {
		e.Message = fmt.Sprintf("%s%% of requests failed in the last %s: at this pace the month's error budget (target %s%%) is gone in %s",
			Percent(100*c.rate()), in, Percent(target), Span(time.Duration(float64(SLOWindow)*(1-target/100)/c.rate())))
		e.Numbers = map[string]float64{"requests": float64(c.Requests), "errors": float64(c.Errors), "target": target}
	}
	switch {
	case over(c.Hour, c.Min5, burnFast):
		what(c.Hour, "hour")
	case over(c.Hour6, c.Min30, burnSlow):
		what(c.Hour6, "6 hours")
	default:
		return e, false
	}
	return e, true
}

type span struct{ from, to time.Time }

// away is when service did not answer: no copy of it, no app at all, the whole
// server, or, seen from outside, one of its hosts.
func away(service string, hosts []string, incidents []Incident, now time.Time) []span {
	var out []span
	for _, i := range incidents {
		switch i.Kind {
		case "incident.edge_down", "incident.server_off":
		case "incident.component_down":
			if i.Service != "zyphron-caddy" { // every visitor comes through it
				continue
			}
		case "incident.service_down":
			if i.Service != service {
				continue
			}
		case "incident.site_down":
			if u, err := url.Parse(i.Subject); err != nil || !slices.Contains(hosts, u.Hostname()) {
				continue
			}
		default:
			continue
		}
		end := now
		if i.EndedAt != nil {
			end = *i.EndedAt
		}
		out = append(out, span{i.StartedAt, end})
	}
	return out
}

// covered is how much of [from, to) the spans cover; what overlaps counts once.
func covered(list []span, from, to time.Time) time.Duration {
	slices.SortFunc(list, func(a, b span) int { return a.from.Compare(b.from) })
	var total time.Duration
	reach := from
	for _, s := range list {
		if s.from.Before(reach) {
			s.from = reach
		}
		if s.to.After(to) {
			s.to = to
		}
		if s.to.After(s.from) {
			total += s.to.Sub(s.from)
			reach = s.to
		}
	}
	return total
}

// SortSLOs puts the least budget first.
func SortSLOs(list []SLO) {
	slices.SortFunc(list, func(a, b SLO) int { return cmp.Or(cmp.Compare(a.Left, b.Left), cmp.Compare(a.Service, b.Service)) })
}
