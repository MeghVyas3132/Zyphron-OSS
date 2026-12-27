// Package ops turns the activity feed into what an operator asks for:
// incidents with their timeline, and a report over a period.
package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// KindReport is the weekly report (emailed).
const KindReport = "report.weekly"

// Incident is one problem from when it was reported until it was resolved.
type Incident struct {
	ID        int64      `json:"id"` // seq of the event that opened it
	Service   string     `json:"service"`
	Subject   string     `json:"subject,omitempty"`
	Kind      string     `json:"kind"`
	Message   string     `json:"message"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"` // nil: still open
	// Events are what happened meanwhile: the problem, what Zyphron did about
	// it, releases of the service, and the end.
	Events []compile.StoredEvent `json:"events"`
}

// Name is what has the problem: a service, "host", or, for a site seen from
// outside, its address.
func (i Incident) Name() string { return cmp.Or(i.Service, i.Subject) }

// Took is how long it lasted (until now while open).
func (i Incident) Took(now time.Time) time.Duration {
	if i.EndedAt != nil {
		now = *i.EndedAt
	}
	return max(now.Sub(i.StartedAt), 0)
}

// Momentary reports kinds that are over when they are reported: no
// ".resolved" ever follows.
func Momentary(kind string) bool {
	return kind == "incident.oom" || kind == "cron.skipped" || strings.HasPrefix(kind, "cert.")
}

// Problem splits a kind into the problem it belongs to and whether it ends it;
// ok is false for events that are no problem.
func Problem(kind string) (problem string, ends, ok bool) {
	if kind == release.KindStableRecovered {
		return release.KindStableUnhealthy, true, true
	}
	problem, ends = strings.CutSuffix(kind, ".resolved")
	for _, p := range []string{"incident.", "host.", "cert.", "cron.", "backup."} {
		if strings.HasPrefix(problem, p) {
			return problem, ends, true
		}
	}
	return "", false, false
}

// Incidents reads events (oldest first) into incidents, newest first.
func Incidents(evs []compile.StoredEvent) []Incident {
	type key struct{ service, kind, subject string }
	open := map[key]*Incident{}
	var all []*Incident
	for _, e := range evs {
		problem, ends, ok := Problem(e.Kind)
		k := key{e.Service, problem, e.Subject}
		cur := open[k]
		// What happens to a service while it has a problem belongs to its story.
		for ok2, i := range open {
			if ok2.service == e.Service && i != cur {
				i.Events = append(i.Events, e)
			}
		}
		switch {
		case !ok:
		case cur != nil:
			cur.Events = append(cur.Events, e)
			if ends {
				at := e.At
				cur.EndedAt = &at
				delete(open, k)
			}
		case !ends:
			i := &Incident{ID: e.Seq, Service: e.Service, Subject: e.Subject, Kind: problem, Message: e.Message, StartedAt: e.At, Events: []compile.StoredEvent{e}}
			all = append(all, i)
			if Momentary(problem) {
				at := e.At
				i.EndedAt = &at
			} else {
				open[k] = i
			}
		}
	}
	out := make([]Incident, 0, len(all))
	for _, i := range all {
		out = append(out, *i)
	}
	slices.SortFunc(out, func(a, b Incident) int { return cmp.Compare(b.ID, a.ID) })
	return out
}

// Lasted is Took, until now.
func (i Incident) Lasted() time.Duration { return i.Took(time.Now()) }

// ServiceTrouble sums a service's incidents over a period.
type ServiceTrouble struct {
	Service   string        `json:"service"`
	Incidents int           `json:"incidents"`
	Time      time.Duration `json:"-"`
	Seconds   int64         `json:"seconds"` // with at least one problem open
}

// Report is what happened on the server over a period.
type Report struct {
	From        time.Time         `json:"from"`
	To          time.Time         `json:"to"`
	Promoted    int               `json:"promoted"`
	RolledBack  int               `json:"rolled_back"`
	Failed      int               `json:"failed"`
	Incidents   int               `json:"incidents"`
	Trouble     []ServiceTrouble  `json:"trouble"`      // services with incidents, the worst first
	Restarts    int               `json:"restarts"`     // copies the agent restarted
	Raises      int               `json:"raises"`       // memory limits raised after a crash
	Images      int               `json:"images"`       // old images removed
	ImagesBytes int64             `json:"images_bytes"` // their size
	Open        []Incident        `json:"open"`
	Host        *plan.HostReading `json:"host,omitempty"`
}

// Build reports on [from, to) from events (oldest first), which may reach back
// further so that incidents already open are known.
func Build(evs []compile.StoredEvent, host *plan.HostReading, from, to time.Time) Report {
	r := Report{From: from, To: to, Host: host, Trouble: []ServiceTrouble{}, Open: []Incident{}}
	for _, e := range evs {
		if e.At.Before(from) || !e.At.Before(to) {
			continue
		}
		switch e.Kind {
		case release.KindPromoted:
			r.Promoted++
		case release.KindRolledBack:
			r.RolledBack++
		case release.KindFailed:
			r.Failed++
		case "care.restarted":
			r.Restarts++
		case "resource.raised":
			r.Raises++
		case "care.cleaned":
			r.Images += int(e.Numbers["images"])
			r.ImagesBytes += int64(e.Numbers["bytes"])
		}
	}
	type span struct{ from, to time.Time }
	spans := map[string][]span{}
	for _, i := range Incidents(evs) {
		end := to
		if i.EndedAt != nil {
			end = *i.EndedAt
		} else if i.StartedAt.Before(to) {
			r.Open = append(r.Open, i)
		}
		if end.Before(from) || !i.StartedAt.Before(to) {
			continue
		}
		r.Incidents++
		s := span{i.StartedAt, end}
		if s.from.Before(from) {
			s.from = from
		}
		if s.to.After(to) {
			s.to = to
		}
		spans[i.Name()] = append(spans[i.Name()], s)
	}
	for svc, list := range spans {
		slices.SortFunc(list, func(a, b span) int { return a.from.Compare(b.from) })
		var total time.Duration
		var reach time.Time
		for _, s := range list { // two problems at once count once
			if s.from.Before(reach) {
				s.from = reach
			}
			if s.to.After(s.from) {
				total += s.to.Sub(s.from)
				reach = s.to
			}
		}
		r.Trouble = append(r.Trouble, ServiceTrouble{Service: svc, Incidents: len(list), Time: total, Seconds: int64(total.Seconds())})
	}
	slices.SortFunc(r.Trouble, func(a, b ServiceTrouble) int {
		return cmp.Or(cmp.Compare(b.Time, a.Time), cmp.Compare(a.Service, b.Service))
	})
	return r
}

// Text is the report as the email and the command line show it.
func (r Report) Text() string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("%s to %s (UTC)", r.From.UTC().Format("2 Jan 15:04"), r.To.UTC().Format("2 Jan 2006 15:04"))
	if len(r.Open) > 0 {
		line("\nNeeds you now:")
		for _, i := range r.Open {
			line("  %s: %s (since %s)", i.Name(), i.Message, i.StartedAt.UTC().Format("2 Jan 15:04"))
		}
	} else {
		line("\nNothing needs you now.")
	}
	line("\nReleases: %d promoted, %d rolled back, %d failed", r.Promoted, r.RolledBack, r.Failed)
	line("Incidents: %d", r.Incidents)
	for _, t := range r.Trouble {
		line("  %s: %d, %s with a problem open", t.Service, t.Incidents, Span(t.Time))
	}
	line("Zyphron did: %d restarts of copies that stopped answering, %d memory limits raised, %d old images removed (%.1f GB)",
		r.Restarts, r.Raises, r.Images, float64(r.ImagesBytes)/(1<<30))
	if h := r.Host; h != nil && h.MemoryTotal > 0 {
		gb := func(n uint64) float64 { return float64(n) / (1 << 30) }
		line("\nServer now: %.1f of %.1f GB memory free", gb(h.MemoryAvailable), gb(h.MemoryTotal))
		for _, d := range h.Disks {
			line("  disk %s: %.1f of %.1f GB free", d.Path, gb(d.Free), gb(d.Total))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// Span is a duration as people say it.
func Span(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
}

// Weekly returns the report event due at now (Mondays from 08:00 UTC, for the
// seven days before), or false. Its id names the week, so storing it again
// after a restart changes nothing.
func Weekly(now time.Time, build func(from, to time.Time) (Report, error)) (release.Event, bool, error) {
	now = now.UTC()
	if now.Weekday() != time.Monday || now.Hour() < 8 {
		return release.Event{}, false, nil
	}
	to := time.Date(now.Year(), now.Month(), now.Day(), 8, 0, 0, 0, time.UTC)
	r, err := build(to.AddDate(0, 0, -7), to)
	if err != nil {
		return release.Event{}, false, err
	}
	return release.Event{ID: "report-" + to.Format(time.DateOnly), Service: "zyphron", Kind: KindReport, Message: r.Text(), At: now}, true, nil
}
