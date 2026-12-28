package ops

import (
	"testing"
	"time"
)

func TestAvailable(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	inc := func(kind, service, subject string, ago, took time.Duration) Incident {
		i := Incident{Kind: kind, Service: service, Subject: subject, StartedAt: now.Add(-ago)}
		if took > 0 {
			end := i.StartedAt.Add(took)
			i.EndedAt = &end
		}
		return i
	}
	const day = 24 * time.Hour
	list := []Incident{
		inc("incident.service_down", "shop-web", "", 2*day, time.Hour),
		inc("incident.site_down", "", "https://shop.example/healthz", 2*day-10*time.Minute, 70*time.Minute), // the same outage, seen from outside, and longer
		inc("incident.server_off", "host", "", day, 6*time.Minute),
		inc("incident.service_down", "shop-api", "", 3*day, time.Hour),       // another service
		inc("incident.site_down", "", "https://other.example/", day, 0),      // another site
		inc("incident.oom", "shop-web", "", 4*day, 0),                        // it went on answering
		inc("incident.service_down", "shop-web", "", 80*day, 24*time.Minute), // before the shown days
	}
	a := Available("shop-web", []string{"shop.example"}, list, now.Add(-100*day), now, 7)
	if len(a.Days) != 7 || a.Down || len(a.Outages) != 2 {
		t.Fatalf("%+v", a)
	}
	if got := a.Outages[1].To.Sub(a.Outages[1].From); got != 80*time.Minute {
		t.Errorf("one outage of 80 minutes, got %s", got)
	}
	if a.Days[4].Down != 80*time.Minute || a.Days[5].Down != 6*time.Minute || a.Days[3].Down != 0 || !a.Days[0].Known {
		t.Errorf("days: %+v", a.Days)
	}
	if want := 100 * (1 - 86.0/(6.5*24*60)); a.Up < want-0.001 || a.Up > want+0.001 {
		t.Errorf("up %f, want %f", a.Up, want)
	}

	// A service of yesterday is not blamed, or praised, for the days before.
	a = Available("new", nil, nil, now.Add(-day), now, 7)
	if a.Days[4].Known || !a.Days[5].Known || a.Up != 100 {
		t.Errorf("%+v", a)
	}
	a = Available("shop-web", nil, []Incident{inc("incident.edge_down", "", "", time.Minute, 0)}, now.Add(-day), now, 7)
	if !a.Down || !a.Outages[0].To.IsZero() {
		t.Errorf("down now: %+v", a)
	}
}
