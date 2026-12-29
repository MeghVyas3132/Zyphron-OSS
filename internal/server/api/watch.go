package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// KindSiteDown is the incident the server opens when the outside-in watcher
// reports a site down; KindSiteDown+".resolved" closes it.
const KindSiteDown = "incident.site_down"

// WatchStore keeps the outside-in watcher's latest heartbeat. The watch
// routes are mounted only when the Store implements it.
type WatchStore interface {
	// SwapWatchHeartbeat stores body as the latest heartbeat and returns the
	// one it replaced (nil before the first), atomically.
	SwapWatchHeartbeat(ctx context.Context, body []byte, events func(prev []byte) []release.Event) ([]release.Event, error)
}

type watchProbe struct {
	URL    string `json:"url"`
	OK     bool   `json:"ok"`
	Status int    `json:"status,omitempty"`
	MS     int64  `json:"ms"`
	Error  string `json:"error,omitempty"`
}

type watchHeartbeat struct {
	Probes  []watchProbe    `json:"probes"`
	Emailed map[string]bool `json:"emailed,omitempty"` // states the watcher emailed while the server was down
}

func (s *server) mountWatch(mux *http.ServeMux, ws WatchStore) {
	mux.Handle("POST /v1/watch/heartbeat", s.auth("watch", func(w http.ResponseWriter, r *http.Request) { s.watchHeartbeat(w, r, ws) }))
	mux.Handle("GET /v1/watch/targets", s.auth("watch", s.watchTargets))
}

// watchTargets lists every routed public host's URL: https://<host>/, or the
// route's health path when it has one. Previews are left out: they come and
// go with pull requests.
func (s *server) watchTargets(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond) // the plan there is now, or none
	defer cancel()
	p, _, err := s.store.WaitForPlanAfter(ctx, 0)
	if err != nil {
		s.fail(w, "plan", err)
		return
	}
	out := []string{}
	for _, rt := range p.Routes {
		if rt.Preview {
			continue
		}
		path := rt.HealthPath
		if path == "" {
			path = "/"
		}
		for _, h := range rt.Hosts {
			out = append(out, "https://"+h+path)
		}
	}
	if p.Dashboard != nil {
		out = append(out, "https://"+p.Dashboard.Host+"/healthz")
	}
	slices.Sort(out)
	writeJSON(w, http.StatusOK, slices.Compact(out))
}

// watchHeartbeat stores the heartbeat and turns a site's change of state
// (the watcher already needs two failed probes to call it down) into
// incident.site_down or its resolution.
func (s *server) watchHeartbeat(w http.ResponseWriter, r *http.Request, ws WatchStore) {
	var hb watchHeartbeat
	if !decode(w, r, &hb) {
		return
	}
	body, err := json.Marshal(hb)
	if err != nil {
		s.fail(w, "heartbeat", err)
		return
	}
	// Both or neither: a change of state stored without its event would never be told.
	fresh, err := ws.SwapWatchHeartbeat(r.Context(), body, func(prev []byte) []release.Event { return siteEvents(prev, hb, time.Now().UTC()) })
	if err != nil {
		s.fail(w, "store heartbeat", err)
		return
	}
	if s.notifier != nil && len(fresh) > 0 {
		s.notifier.Notify(fresh)
	}
	w.WriteHeader(http.StatusNoContent)
}

// siteEvents are the sites that went down or came back since the heartbeat before.
func siteEvents(prevBody []byte, hb watchHeartbeat, now time.Time) []release.Event {
	var prev watchHeartbeat
	if len(prevBody) > 0 {
		_ = json.Unmarshal(prevBody, &prev) // a bad old body: every site counts as unseen
	}
	was := map[string]bool{}
	for _, p := range prev.Probes {
		was[p.URL] = p.OK
	}
	var evs []release.Event
	for _, p := range hb.Probes {
		ok, seen := was[p.URL]
		// The watcher emailed this state itself while the server was unreachable.
		emailed, told := hb.Emailed[p.URL]
		notified := told && emailed == p.OK
		n := len(evs)
		switch {
		case !p.OK && (!seen || ok):
			detail := fmt.Sprintf("status %d", p.Status)
			if p.Error != "" {
				detail = p.Error
			}
			evs = append(evs, release.Event{ID: fmt.Sprintf("site-down-%s-%d", p.URL, now.UnixNano()), Kind: KindSiteDown, Subject: p.URL, At: now,
				Message: fmt.Sprintf("%s is down as seen from outside (%s)", p.URL, detail)})
		case p.OK && seen && !ok:
			evs = append(evs, release.Event{ID: fmt.Sprintf("site-up-%s-%d", p.URL, now.UnixNano()), Kind: KindSiteDown + ".resolved", Subject: p.URL, At: now,
				Message: fmt.Sprintf("%s answers again from outside (status %d in %d ms)", p.URL, p.Status, p.MS)})
		}
		if len(evs) > n {
			evs[n].Notified = notified
		}
	}
	// A site that was down and is no longer checked (its domain or service was
	// removed) has no incident any more.
	for u, ok := range was {
		if !ok && !slices.ContainsFunc(hb.Probes, func(p watchProbe) bool { return p.URL == u }) {
			evs = append(evs, release.Event{ID: fmt.Sprintf("site-gone-%s-%d", u, now.UnixNano()), Kind: KindSiteDown + ".resolved", Subject: u, At: now,
				Message: u + " is not checked any more", Notified: true})
		}
	}
	return evs
}
