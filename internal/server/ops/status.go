package ops

import (
	"cmp"
	"slices"
	"time"
)

// Day is one day of a service as its status page shows it.
type Day struct {
	At    time.Time // its midnight, UTC
	Down  time.Duration
	Known bool // the service ran at some time of it
}

// Outage is a time a service did not answer.
type Outage struct{ From, To time.Time } // To is zero while it lasts

// Availability is how a service answered, day by day.
type Availability struct {
	Days    []Day    // oldest first, today last
	Up      float64  // percent of the time it was there
	Outages []Outage // newest first
	Down    bool     // now
}

// Available works out service's last n days. Hosts are its own, for what the
// outside monitor saw; since is when it first ran.
func Available(service string, hosts []string, incidents []Incident, since, now time.Time, n int) Availability {
	now = now.UTC()
	spans := away(service, hosts, incidents, now)
	today := now.Truncate(24 * time.Hour)
	first := today.AddDate(0, 0, 1-n)
	a := Availability{Up: 100}
	for i := range n {
		at := first.AddDate(0, 0, i)
		from, to := at, at.AddDate(0, 0, 1)
		if since.After(from) {
			from = since
		}
		if to.After(now) {
			to = now
		}
		d := Day{At: at, Known: from.Before(to)}
		if d.Known {
			d.Down = covered(spans, from, to)
		}
		a.Days = append(a.Days, d)
	}
	if since.After(first) {
		first = since
	}
	if all := now.Sub(first); all > 0 {
		a.Up = 100 * (1 - covered(spans, first, now).Seconds()/all.Seconds())
	}
	for _, s := range merged(spans) { // several alarms can be about one outage
		if s.to.Before(first) {
			continue
		}
		o := Outage{From: s.from, To: s.to}
		if !s.to.Before(now) {
			o.To, a.Down = time.Time{}, true
		}
		a.Outages = append(a.Outages, o)
	}
	slices.Reverse(a.Outages)
	return a
}

// merged joins spans that touch, oldest first.
func merged(list []span) []span {
	list = slices.Clone(list)
	slices.SortFunc(list, func(a, b span) int { return cmp.Or(a.from.Compare(b.from), a.to.Compare(b.to)) })
	var out []span
	for _, s := range list {
		if n := len(out); n > 0 && !s.from.After(out[n-1].to.Add(time.Minute)) {
			if s.to.After(out[n-1].to) {
				out[n-1].to = s.to
			}
			continue
		}
		out = append(out, s)
	}
	return out
}
