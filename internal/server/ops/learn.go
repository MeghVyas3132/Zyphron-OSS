package ops

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// LearnFor is how far back learning looks: what an app did last season says
// little about it now.
const LearnFor = 8 * 7 * 24 * time.Hour

const (
	learnSamples = 3   // of the same hour before it counts as usual
	busyHours    = 24  // with real traffic before a copy's capacity is known
	busyRequests = 300 // an hour with fewer says more about idling than serving
	memoryDays   = 7   // before memory advice
	leakDays     = 5   // memory must have grown on each of them

	// newNormal is how long something wrong may last before it is how things are now.
	newNormal = 3 * 24 * time.Hour
)

// Learned is what a service's own past says about it. It is worked out anew from
// the stored hours every time, so nothing in it can be out of date; forgetting is
// a date before which hours do not count.
type Learned struct {
	Service string `json:"service"`
	Hours   int    `json:"hours"` // it was learned from
	// Usual is requests a minute for each hour of the week in UTC, Monday 0:00
	// first; -1: not known yet.
	Usual []float64 `json:"usual"`
	// PerCore is how many requests a minute one core serves; 0: not known yet.
	PerCore float64 `json:"per_core,omitempty"`
	// MemoryMB is what one copy needs, with room to spare; 0: not known yet.
	MemoryMB int `json:"memory_mb,omitempty"`
	// LeakFull is when a copy whose memory only grows reaches its limit.
	LeakFull *time.Time `json:"leak_full,omitempty"`
}

// Learn works out what is usual for service from its hourly points, oldest
// first. Hours in which something was wrong with it or the server are left out:
// an outage must not become normal.
func Learn(service string, hours []plan.MetricPoint, incidents []Incident, now time.Time) Learned {
	l := Learned{Service: service, Usual: make([]float64, 7*24)}
	var good []plan.MetricPoint
	for _, p := range hours {
		if end := p.At.Add(time.Hour); !end.After(now) && p.Copies > 0 && !troubledHour(service, p.At, end, incidents) {
			good = append(good, p)
		}
	}
	l.Hours = len(good)

	week, day := make([][]float64, 7*24), make([][]float64, 24)
	var perCore []float64
	for _, p := range good {
		rate := float64(p.Requests) / 60
		week[hourOfWeek(p.At)] = append(week[hourOfWeek(p.At)], rate)
		day[p.At.UTC().Hour()] = append(day[p.At.UTC().Hour()], rate)
		if p.Requests >= busyRequests && p.CPU > 0 {
			perCore = append(perCore, rate/p.CPU)
		}
	}
	for h := range l.Usual {
		switch {
		case len(week[h]) >= learnSamples:
			l.Usual[h] = quantile(week[h], 0.5)
		case len(day[h%24]) >= learnSamples: // until there are weeks, days
			l.Usual[h] = quantile(day[h%24], 0.5)
		default:
			l.Usual[h] = -1
		}
	}
	if len(perCore) >= busyHours {
		l.PerCore = quantile(perCore, 0.25) // its worse hours: better a copy too many
	}
	l.memory(good, now)
	return l
}

// Drills are the times of drills, as incidents: what an app did under made-up
// load is not usual for it.
func Drills(evs []compile.StoredEvent) []Incident {
	var out []Incident
	for _, e := range evs {
		if strings.HasPrefix(e.Kind, "drill.") {
			at := e.At
			out = append(out, Incident{Service: e.Service, Kind: "incident.drill", StartedAt: at.Add(-time.Duration(e.Numbers["seconds"] * float64(time.Second))), EndedAt: &at})
		}
	}
	return out
}

func troubledHour(service string, from, to time.Time, incidents []Incident) bool {
	return slices.ContainsFunc(incidents, func(i Incident) bool {
		about := i.Service == service || i.Service == "host" || strings.HasPrefix(i.Service, "zyphron-")
		// Advice about the future does not make the hours before it bad ones.
		if !about || i.Kind == KindLeak || !strings.HasPrefix(i.Kind, "incident.") {
			return false
		}
		return i.StartedAt.Before(to) && (i.EndedAt == nil || i.EndedAt.After(from)) && from.Before(i.StartedAt.Add(newNormal))
	})
}

func hourOfWeek(t time.Time) int {
	t = t.UTC()
	return (int(t.Weekday())+6)%7*24 + t.Hour()
}

// At is the usual requests a minute at t.
func (l Learned) At(t time.Time) (float64, bool) {
	if len(l.Usual) != 7*24 || l.Usual[hourOfWeek(t)] < 0 {
		return 0, false
	}
	return l.Usual[hourOfWeek(t)], true
}

// Ahead is how many copies of cpus cores the usual traffic of the next quarter
// of an hour needs; 0: not known.
func (l Learned) Ahead(now time.Time, cpus float64) int {
	rate, ok := l.At(now.Add(15 * time.Minute))
	if !ok || l.PerCore <= 0 || cpus <= 0 {
		return 0
	}
	return int(math.Ceil(rate / (l.PerCore * cpus * scaleTo)))
}

// Quietest is the hour of the day, in UTC, with the least usual traffic.
func (l Learned) Quietest() (int, bool) {
	best, at := math.Inf(1), -1
	for h := range 24 {
		sum := 0.0
		for d := range 7 {
			if v := l.Usual[d*24+h]; v < 0 {
				return 0, false
			} else {
				sum += v
			}
		}
		if sum < best {
			best, at = sum, h
		}
	}
	return at, true
}

// QuietHour is when, within a day of now, all services together usually have the
// least traffic; false while one of their hours is not known yet.
func QuietHour(ls []Learned, now time.Time) (time.Time, bool) {
	best, at := math.Inf(1), time.Time{}
	for h := range 24 {
		t := now.UTC().Truncate(time.Hour).Add(time.Duration(h+1) * time.Hour)
		sum := 0.0
		for _, l := range ls {
			v, ok := l.At(t)
			if !ok {
				return time.Time{}, false
			}
			sum += v
		}
		if sum < best {
			best, at = sum, t
		}
	}
	return at, len(ls) > 0
}

// From says how much it was learned from.
func (l Learned) From() string {
	if l.Hours == 1 {
		return "1 hour without trouble"
	}
	return fmt.Sprintf("%d hours without trouble", l.Hours)
}

// Lines says what was learned in plain words.
func (l Learned) Lines() []string {
	var out []string
	busiest, at := 0.0, -1
	for h, v := range l.Usual {
		if v > busiest {
			busiest, at = v, h
		}
	}
	if quiet, ok := l.Quietest(); !ok {
		out = append(out, "Its usual week: not known yet, a few more days are needed")
	} else if at < 0 {
		out = append(out, "Usually nobody visits it")
	} else {
		day := time.Weekday((at/24 + 1) % 7)
		out = append(out, fmt.Sprintf("Busiest on %s at %02d:00 UTC, with about %.0f requests a minute; quietest at %02d:00 UTC", day, at%24, busiest, quiet))
	}
	if l.PerCore > 0 {
		out = append(out, fmt.Sprintf("One CPU core serves about %.0f requests a minute", l.PerCore))
	}
	if l.MemoryMB > 0 {
		out = append(out, fmt.Sprintf("A copy needs about %d MB of memory, with room to spare", l.MemoryMB))
	}
	if l.LeakFull != nil {
		out = append(out, "Its memory only grows: full around "+l.LeakFull.Format("2 January"))
	}
	return out
}

// memory learns what a copy needs, and whether its memory only ever grows.
func (l *Learned) memory(hours []plan.MetricPoint, now time.Time) {
	days := map[int]bool{}
	var peaks []float64
	for _, p := range hours {
		days[int(now.Sub(p.At).Hours()/24)] = true
		peaks = append(peaks, float64(p.MemMax)/float64(p.Copies))
	}
	if len(days) >= memoryDays {
		mb := quantile(peaks, 0.99) * 1.25 / (1 << 20)
		l.MemoryMB = int(math.Ceil(mb/32)) * 32
	}

	// The least memory of each day: caches and busy hours come and go, what is
	// never given back stays. A restart begins anew.
	var lows []float64 // newest day first
	var limit float64
	for d := range 14 {
		low, known, restarted := math.Inf(1), 0, false
		for _, p := range hours {
			if age := now.Sub(p.At); age >= time.Duration(d)*24*time.Hour && age < time.Duration(d+1)*24*time.Hour {
				low = min(low, float64(p.Mem)/float64(p.Copies))
				known++
				restarted = restarted || p.Restarts > 0
				if limit == 0 {
					limit = float64(p.MemLimit)
				}
			}
		}
		if known < 12 || restarted || len(lows) > 0 && low >= lows[len(lows)-1] {
			break
		}
		lows = append(lows, low)
	}
	if n := len(lows); n > leakDays && limit > 0 && lows[0] >= 1.2*lows[n-1] {
		perDay := (lows[0] - lows[n-1]) / float64(n-1)
		if left := (limit - lows[0]) / perDay; left < 14 {
			at := now.Add(time.Duration(max(left, 0) * 24 * float64(time.Hour))).UTC()
			l.LeakFull = &at
		}
	}
}

func quantile(v []float64, q float64) float64 {
	v = slices.Sorted(slices.Values(v))
	return v[min(int(q*float64(len(v))), len(v)-1)]
}

// Feed kinds of what learning finds.
const (
	KindLeak       = "incident.memory_leak"
	KindTrafficLow = "incident.traffic_low" // far fewer visitors than usual at this hour
)

const (
	trafficWindow = 30 * time.Minute
	trafficLeast  = 100 // requests usual in the window, or chance decides
)

// Missing reports whether far fewer requests than usual came in the last half
// hour, and what was usual. back is true once enough come again: a quiet hour, in
// which few are usual, tells nothing.
func (l Learned) Missing(got int, now time.Time) (missing, back bool, usual float64) {
	a, ok1 := l.At(now.Add(-trafficWindow))
	b, ok2 := l.At(now)
	if !ok1 || !ok2 {
		return false, true, 0 // nothing is known, so nothing is missing
	}
	usual = min(a, b) * trafficWindow.Minutes() // the lower of two hours at a change
	return usual >= trafficLeast && float64(got) < usual/10, usual >= trafficLeast && float64(got) >= usual*0.3, usual
}
