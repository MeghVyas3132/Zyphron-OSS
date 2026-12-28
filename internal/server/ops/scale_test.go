package ops

import (
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// load is a service of copies with a limit of one core each, whose minutes up to
// now used cpu cores.
func load(copies int, cpu ...float64) Load {
	l := Load{Copies: copies, Min: 1, Max: 8, CPUs: 1, Now: t0.Add(time.Hour)}
	for i, c := range cpu {
		l.Minutes = append(l.Minutes, plan.MetricPoint{At: l.Now.Add(-time.Duration(len(cpu)-i) * time.Minute), CPU: c, Copies: copies})
	}
	return l
}

func steady(n int, cpu float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = cpu
	}
	return out
}

func TestScaleRules(t *testing.T) {
	throttled := load(1, 0.3, 0.3)
	for i := range throttled.Minutes {
		throttled.Minutes[i].Throttled = 30
	}
	just := load(2, 1.9, 1.9, 1.9)
	just.Changed = just.Now.Add(-2 * time.Minute)
	recent := load(3, steady(10, 0.1)...)
	recent.Changed = recent.Now.Add(-5 * time.Minute)
	old := load(1, 0.9, 0.9)
	old.Now = old.Now.Add(10 * time.Minute)
	for name, c := range map[string]struct {
		l    Load
		want int
	}{
		"nothing known":                       {load(2), 2},
		"one busy minute":                     {load(1, 0.1, 0.9), 1},
		"two busy minutes":                    {load(1, 0.1, 0.75, 0.75), 2},
		"what the load needs":                 {load(2, 1.5, 1.5), 3},
		"at most double":                      {load(2, 5, 5), 4},
		"held back by its limit":              {throttled, 2},
		"the new copies have not worked yet":  {just, 2},
		"numbers from before the agent stops": {old, 1},
		"quiet for ten minutes":               {load(3, steady(10, 0.1)...), 2},
		"quiet, but changed lately":           {recent, 3},
		"one busy minute in ten":              {load(3, append(steady(9, 0.1), 1.1)...), 3},
		"too little known":                    {load(3, 0.1, 0.1, 0.1), 3},
		"never below the least":               {load(1, steady(10, 0)...), 1},
	} {
		if got, why := c.l.Want(); got != c.want || (got != c.l.Copies) != (why != "") {
			t.Errorf("%s: %d (%s), want %d", name, got, why, c.want)
		}
	}
	// Whatever it grows to must not look quiet enough to shrink at once.
	for copies := 1; copies <= 8; copies++ {
		for cpu := 0.0; cpu < 10; cpu += 0.05 {
			to, _ := load(copies, cpu, cpu).Want()
			if back, _ := load(to, steady(10, min(cpu, float64(to)))...).Want(); to > copies && back <= copies {
				t.Fatalf("%d copies at %.2f cores grow to %d and back to %d", copies, cpu, to, back)
			}
		}
	}
}

func TestFullAndEased(t *testing.T) {
	if !load(1, steady(10, 0.95)...).Full() || load(1, append(steady(9, 0.95), 0.5)...).Full() || load(1, 0.95, 0.95).Full() {
		t.Error("full")
	}
	if !load(1, 0.9, 0.2, 0.2, 0.2).Eased() || load(1, 0.2, 0.2, 0.8).Eased() || load(1, 0.2).Eased() || !load(1).Eased() {
		t.Error("eased")
	}
}
