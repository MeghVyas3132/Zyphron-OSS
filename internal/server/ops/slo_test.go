package ops

import (
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func TestMeasure(t *testing.T) {
	now := t0.Add(SLOWindow)
	ended := t0.Add(43*time.Minute + 12*time.Second)
	down := []Incident{
		{Service: "a-web", Kind: "incident.service_down", StartedAt: t0.Add(-time.Hour), EndedAt: &ended}, // began before the window
		{Service: "host", Kind: "incident.edge_down", StartedAt: t0.Add(10 * time.Minute), EndedAt: &ended},
		{Service: "b-web", Kind: "incident.service_down", StartedAt: t0},
	}
	for name, c := range map[string]struct {
		target    float64
		c         Count
		incidents []Incident
		left      float64
	}{
		"nothing happened":                {99.9, Count{}, nil, 1},
		"half of the requests' budget":    {99.9, Count{100000, 50}, nil, 0.5},
		"one failure on a quiet site":     {99.9, Count{20, 1}, nil, 0.9},
		"spent":                           {99.9, Count{100000, 400}, nil, 0},
		"43 minutes down is all of 99.9%": {99.9, Count{100, 0}, down, 0},
		"and a fifth of 99.5%":            {99.5, Count{100, 0}, down, 0.8},
	} {
		if s := Measure("a-web", c.target, true, c.c, c.incidents, SLOWindow, time.Time{}, now); s.Left != c.left {
			t.Errorf("%s: %+v", name, s)
		}
	}
	s := Measure("a-web", 99.9, true, Count{1000000, 1}, down, SLOWindow, time.Time{}, now)
	if s.String() != "99.999% of 1000000 requests answered in 30 days, down for 43m. 0% of its error budget is left (target 99.9%)" {
		t.Error(s)
	}
}

func TestAFewRequestsSayWhy(t *testing.T) {
	s := Measure("a-web", 99.9, true, Count{181, 1}, nil, SLOWindow, time.Time{}, t0)
	if s.String() != "99.447% of 181 requests answered in 30 days. 90% of its error budget is left (target 99.9%; with so few requests, 10 may fail)" {
		t.Error(s)
	}
}

func TestPace(t *testing.T) {
	for _, c := range []struct {
		left          float64
		own, troubled bool
		want          Pace
	}{{1, true, false, Free}, {0.25, true, false, Free}, {0.2, true, false, Slow}, {0, true, false, Wait}, {0, true, true, Free}, {0, false, false, Free}} {
		if got := (SLO{Left: c.left, Own: c.own}).Pace(c.troubled); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestBurn(t *testing.T) {
	ev := func(kind string) []compile.StoredEvent {
		return []compile.StoredEvent{{Event: release.Event{Service: "a-web", Kind: kind}}}
	}
	bad, good := Count{1000, 100}, Count{1000, 0}
	for name, c := range map[string]struct {
		c    Counts
		open []compile.StoredEvent
		want string
	}{
		"an hour of failures":            {Counts{Hour: bad, Min5: bad}, nil, KindBurn},
		"over by now":                    {Counts{Hour: bad, Min5: good, Hour6: bad, Min30: good}, nil, ""},
		"slow but steady":                {Counts{Hour: Count{1000, 40}, Min5: Count{100, 4}, Hour6: Count{6000, 240}, Min30: Count{500, 20}}, nil, KindBurn},
		"a few on a quiet site":          {Counts{Hour: Count{20, 9}, Min5: Count{2, 2}}, nil, ""},
		"said already":                   {Counts{Hour: bad, Min5: bad, Min30: bad}, ev(KindBurn), ""},
		"another incident says it":       {Counts{Hour: bad, Min5: bad}, ev("incident.service_down"), ""},
		"answered again":                 {Counts{Hour: bad, Min30: good}, ev(KindBurn), KindBurn + ".resolved"},
		"nobody comes while it is broke": {Counts{Hour: bad}, ev(KindBurn), KindBurn + ".resolved"},
	} {
		e, ok := Burn("a-web", 99.5, c.c, c.open, t0)
		if ok != (c.want != "") || ok && e.Kind != c.want {
			t.Errorf("%s: %v %+v", name, ok, e)
		}
	}
	if e, _ := Burn("a-web", 99.5, Counts{Hour: bad, Min5: bad}, nil, t0); !strings.Contains(e.Message, "10% of requests failed in the last hour") || !strings.Contains(e.Message, "gone in 36h") {
		t.Error(e.Message)
	}
	// A low target can still burn: the limit never passes half of the requests.
	if _, ok := Burn("a-web", 90, Counts{Hour: Count{100, 60}, Min5: Count{10, 6}}, nil, t0); !ok {
		t.Error("90% never burns")
	}
}
