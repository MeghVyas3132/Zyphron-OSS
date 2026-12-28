package web

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

const (
	statusDays   = 90
	statusPast   = 14 * 24 * time.Hour // outages told one by one
	statusFresh  = 20 * time.Second    // visitors share one answer: the page is public
	statusLittle = 10 * time.Minute    // down on one day: amber, more is red
)

// statusPage is what everybody may know about a project: which of its services
// answer, and when they did not. Never why, what they run or on what.
type statusPage struct {
	Project  string
	Services []statusService
	Mode     string // the worst of them
	Now      string
	Past     []statusOutage
	At       time.Time
}

type statusService struct {
	Name  string
	Host  string
	Mode  string // go, wait, stop
	State string
	Up    string
	Since string // "" when longer than the page shows
	Bars  []statusBar
}

type statusBar struct {
	X     int
	Mode  string
	Title string
}

type statusOutage struct {
	Service string
	ops.Outage
	Took string
}

type keptStatus struct {
	page *statusPage
	at   time.Time
}

func (h *handler) status(w http.ResponseWriter, r *http.Request) {
	p, err := h.statusOf(r.Context(), r.PathValue("p"), time.Now())
	if err != nil {
		h.Log.Error("status page", "err", err)
		http.Error(w, "The state is not known right now. Try again in a minute.", http.StatusServiceUnavailable)
		return
	}
	if p == nil { // the same for a project without one and for none at all
		http.NotFound(w, r)
		return
	}
	h.render(w, http.StatusOK, "status", p)
}

func (h *handler) statusOf(ctx context.Context, project string, now time.Time) (*statusPage, error) {
	ok, err := h.DB.StatusPage(ctx, project) // asked every time: one that is taken away is gone at once
	if err != nil || !ok {
		return nil, err
	}
	h.statusMu.Lock() // one at a time: a crowd waits for one answer, not the database for a crowd
	defer h.statusMu.Unlock()
	if k, ok := h.statusKept[project]; ok && now.Sub(k.at) < statusFresh {
		return k.page, nil
	}
	since, ok, err := h.DB.StatusSince(ctx, project)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	b, _, err := h.board(ctx, project)
	if err != nil {
		return nil, err
	}
	evs, err := h.DB.IncidentEvents(ctx, now.Add(-statusDays*24*time.Hour))
	if err != nil {
		return nil, err
	}
	incidents := ops.Incidents(evs)
	p := &statusPage{Project: project, Mode: "go", Now: "Everything answers", At: now.UTC()}
	if len(b.Projects) > 0 {
		for _, l := range b.Projects[0].Lines {
			from, ran := since[l.Name]
			if l.Worker || !ran || len(l.Hosts) == 0 {
				continue
			}
			p.add(l.Name, l.Hosts, incidents, from, now)
		}
	}
	slices.SortStableFunc(p.Past, func(a, b statusOutage) int { return b.From.Compare(a.From) })
	if len(p.Services) == 0 {
		p.Mode, p.Now = "", "Nothing is online yet"
	}
	if h.statusKept == nil {
		h.statusKept = map[string]keptStatus{}
	}
	h.statusKept[project] = keptStatus{p, now}
	return p, nil
}

func (p *statusPage) add(name string, hosts []string, incidents []ops.Incident, since, now time.Time) {
	id := p.Project + "-" + name
	a := ops.Available(id, hosts, incidents, since, now, statusDays)
	s := statusService{Name: name, Host: hosts[0], Mode: "go", State: "Answers", Up: ops.Percent(a.Up) + "%"}
	errs := slices.ContainsFunc(incidents, func(i ops.Incident) bool {
		return i.EndedAt == nil && i.Service == id && i.Kind == "incident.errors_high"
	})
	switch {
	case a.Down:
		s.Mode, s.State = "stop", "Does not answer"
		p.Mode, p.Now = "stop", "Something does not answer"
	case errs:
		s.Mode, s.State = "wait", "Some requests fail"
		if p.Mode == "go" {
			p.Mode, p.Now = "wait", "Some requests fail"
		}
	}
	if !a.Days[0].Known {
		s.Since = since.UTC().Format("2 Jan")
	}
	for i, d := range a.Days {
		bar := statusBar{X: i * 4, Mode: "off", Title: d.At.Format("2 Jan") + ": not online yet"}
		if d.Known {
			switch {
			case d.Down < time.Second:
				bar.Mode, bar.Title = "go", d.At.Format("2 Jan")+": always answered"
			default:
				bar.Mode, bar.Title = "wait", fmt.Sprintf("%s: away for %s", d.At.Format("2 Jan"), ops.Span(d.Down))
				if d.Down > statusLittle {
					bar.Mode = "stop"
				}
			}
		}
		s.Bars = append(s.Bars, bar)
	}
	for _, o := range a.Outages {
		end := o.To
		if end.IsZero() {
			end = now
		}
		if now.Sub(end) < statusPast {
			p.Past = append(p.Past, statusOutage{Service: name, Outage: o, Took: ops.Span(end.Sub(o.From))})
		}
	}
	p.Services = append(p.Services, s)
}
