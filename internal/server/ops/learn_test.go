package ops

import (
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// monday is a Monday at midnight UTC.
var monday = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

// history is hourly points for days before monday, changed by f.
func history(days int, f func(p *plan.MetricPoint)) []plan.MetricPoint {
	var out []plan.MetricPoint
	for h := days * 24; h > 0; h-- {
		p := plan.MetricPoint{At: monday.Add(-time.Duration(h) * time.Hour), Copies: 1, Mem: 100 << 20, MemMax: 120 << 20, MemLimit: 512 << 20}
		if hr := p.At.Hour(); hr >= 9 && hr < 17 { // office hours
			p.Requests, p.CPU = 6000, 0.1 // 100 a minute, 1000 a minute per core
		}
		if f != nil {
			f(&p)
		}
		out = append(out, p)
	}
	return out
}

func TestLearnUsual(t *testing.T) {
	if l := Learn("a", history(2, nil), nil, monday); l.PerCore != 0 || l.MemoryMB != 0 {
		t.Fatalf("two days are no pattern: %+v", l)
	} else if _, ok := l.At(monday); ok {
		t.Fatal("an hour seen twice is not usual")
	}
	// Days are enough at first; weeks then tell Saturday from Friday.
	quietSaturday := func(p *plan.MetricPoint) {
		if p.At.Weekday() == time.Saturday {
			p.Requests, p.CPU = 0, 0
		}
	}
	saturday := monday.Add(5*24*time.Hour + 10*time.Hour)
	if v, ok := Learn("a", history(7, quietSaturday), nil, monday).At(saturday); !ok || v != 100 {
		t.Fatalf("after a week: %v %v", v, ok)
	}
	l := Learn("a", history(28, quietSaturday), nil, monday)
	if v, ok := l.At(saturday); !ok || v != 0 {
		t.Fatalf("after four weeks: %v %v", v, ok)
	}
	if v, _ := l.At(saturday.Add(-24 * time.Hour)); v != 100 || l.PerCore < 999 || l.PerCore > 1001 {
		t.Fatalf("Friday %v, a core %v", v, l.PerCore)
	}
	if h, ok := l.Quietest(); !ok || h != 0 {
		t.Fatalf("quietest %d %v", h, ok)
	}
	// 100 a minute need 0.1 core: with half a core a copy one is enough, with a
	// tenth it takes two to stay at half.
	morning := monday.Add(8*time.Hour + 50*time.Minute) // the next quarter hour is 9:05
	if a, b := l.Ahead(morning, 0.5), l.Ahead(morning, 0.1); a != 1 || b != 2 {
		t.Fatalf("ahead %d, %d", a, b)
	}
	if l.Ahead(monday, 0.1) != 0 {
		t.Fatal("nothing is needed at night")
	}
}

func TestLearnLeavesOutagesOut(t *testing.T) {
	// It was down every working day of the last three weeks but served nothing
	// worth learning then.
	var down []Incident
	hours := history(28, func(p *plan.MetricPoint) {
		if monday.Sub(p.At) <= 21*24*time.Hour && p.Requests > 0 {
			p.Requests, p.CPU = 0, 0
			end := p.At.Add(time.Hour)
			down = append(down, Incident{Service: "a", Kind: "incident.service_down", StartedAt: p.At, EndedAt: &end})
		}
	})
	at := monday.Add(10 * time.Hour)
	if v, ok := Learn("a", hours, down, monday).At(at); !ok || v != 100 {
		t.Fatalf("with incidents: %v %v", v, ok)
	}
	// Fewer visitors for good are no outage: an incident nobody ends stops
	// keeping its hours out after three days.
	gone := []Incident{{Service: "a", Kind: KindTrafficLow, StartedAt: monday.Add(-21 * 24 * time.Hour)}}
	if v, _ := Learn("a", hours, gone, monday).At(at); v != 0 {
		t.Fatalf("visitors gone for three weeks: %v is still usual", v)
	}
	for i := range down {
		down[i].Service = "b"
	}
	if v, _ := Learn("a", hours, down, monday).At(at); v != 0 {
		t.Fatalf("another app's incidents: %v", v)
	}
}

func TestMissingVisitors(t *testing.T) {
	l := Learn("a", history(28, nil), nil, monday)
	noon, night := monday.Add(12*time.Hour), monday.Add(2*time.Hour)
	for name, c := range map[string]struct {
		got           int
		at            time.Time
		missing, back bool
	}{
		"as usual":         {3000, noon, false, true},
		"a slow day":       {1000, noon, false, true},
		"hardly anyone":    {200, noon, true, false},
		"between":          {600, noon, false, false},
		"nobody at night":  {0, night, false, false},
		"the day just ran": {0, monday.Add(17*time.Hour + 5*time.Minute), false, false},
	} {
		if m, b, _ := l.Missing(c.got, c.at); m != c.missing || b != c.back {
			t.Errorf("%s: missing %v back %v", name, m, b)
		}
	}
}

func TestLearnMemory(t *testing.T) {
	grow := func(perDay int64) func(*plan.MetricPoint) {
		return func(p *plan.MetricPoint) {
			p.Mem = 400<<20 - int64(monday.Sub(p.At).Hours()/24*float64(perDay<<20))
			p.MemMax = p.Mem
		}
	}
	l := Learn("a", history(10, grow(20)), nil, monday)
	if l.LeakFull == nil || l.LeakFull.Sub(monday) < 5*24*time.Hour || l.LeakFull.Sub(monday) > 7*24*time.Hour {
		t.Fatalf("20 MB a day with 112 MB left: %v", l.LeakFull)
	}
	if l.MemoryMB < 480 || l.MemoryMB > 512 {
		t.Fatalf("needs %d MB", l.MemoryMB)
	}
	for name, h := range map[string][]plan.MetricPoint{
		"steady":           history(14, nil),
		"grows but slowly": history(14, grow(3)),
		"too short":        history(4, grow(20)),
		"restarted":        history(10, func(p *plan.MetricPoint) { grow(20)(p); p.Restarts = b2i(monday.Sub(p.At) == 50*time.Hour) }),
		"warmed up, then steady": history(10, func(p *plan.MetricPoint) {
			if p.Mem = 300 << 20; monday.Sub(p.At) > 8*24*time.Hour {
				p.Mem = 100 << 20
			}
		}),
	} {
		if l := Learn("a", h, nil, monday); l.LeakFull != nil {
			t.Errorf("%s: called a leak, full %v", name, l.LeakFull)
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestQuietHour(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 30, 0, 0, time.UTC)
	a, b := Learned{Usual: make([]float64, 7*24)}, Learned{Usual: make([]float64, 7*24)}
	for i := range a.Usual {
		a.Usual[i], b.Usual[i] = 10, 10
	}
	a.Usual[hourOfWeek(now.Add(15*time.Hour))], b.Usual[hourOfWeek(now.Add(15*time.Hour))] = 1, 8 // 01:00
	b.Usual[hourOfWeek(now.Add(4*time.Hour))] = 0                                                 // 14:00, quiet for b only
	if at, ok := QuietHour([]Learned{a, b}, now); !ok || !at.Equal(time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)) {
		t.Fatal(at, ok)
	}
	b.Usual[hourOfWeek(now.Add(9*time.Hour))] = -1
	if at, ok := QuietHour([]Learned{a, b}, now); ok {
		t.Fatal("guessed", at)
	}
	if _, ok := QuietHour(nil, now); ok {
		t.Fatal("no services, no answer")
	}
}
