package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
)

func TestDraw(t *testing.T) {
	from := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	mem := measure{title: "Memory", val: has(func(p api.MetricValue) float64 { return float64(p.Mem) }), unit: bytesOf, bytes: true, limit: 256 << 20}
	at := func(min int, mb int64) api.MetricValue {
		return api.MetricValue{MetricPoint: plan.MetricPoint{At: from.Add(time.Duration(min) * time.Minute), Mem: mb << 20}}
	}
	// Two stretches with the agent away between them, the second a lone point.
	c := draw(mem, []api.MetricValue{at(0, 100), at(1, 200), at(2, 100), at(8, 50)}, from, from.Add(10*time.Minute), time.Minute)
	if strings.Count(c.Line, "M") != 2 || strings.Count(c.Fill, "Z") != 2 || !strings.HasPrefix(c.Line, "M0 ") {
		t.Errorf("a gap is a gap: %s", c.Line)
	}
	if c.Limit == "" || c.LimitAt != "256 MB" || c.Highest != "200 MB" || c.Average != "113 MB" {
		t.Errorf("%+v", c)
	}
	var pts [][3]any
	if err := json.Unmarshal([]byte(c.Points), &pts); err != nil || len(pts) != 4 || pts[3][0] != 0.8 || pts[1][2] != "200 MB" {
		t.Errorf("%v %v", pts, err)
	}
	// Far under its limit, the use itself fills the chart.
	if c := draw(mem, []api.MetricValue{at(0, 3)}, from, from.Add(time.Hour), time.Minute); c.Limit != "" || c.Top != "3 MB" {
		t.Errorf("%+v", c)
	}
	if c := draw(mem, nil, from, from.Add(time.Hour), time.Minute); !c.Empty {
		t.Errorf("%+v", c)
	}
	share := measure{unit: plain("%"), busy: true, val: func(p api.MetricValue) (float64, bool) { return 100 * float64(p.Errors) / float64(p.Requests), true }}
	busy := api.MetricValue{MetricPoint: plan.MetricPoint{At: from, Requests: 99}}
	failed := api.MetricValue{MetricPoint: plan.MetricPoint{At: from.Add(time.Minute), Requests: 1, Errors: 1}}
	if c := draw(share, []api.MetricValue{busy, failed}, from, from.Add(time.Hour), time.Minute); c.Average != "1%" {
		t.Errorf("one failure in 100 requests is %s", c.Average)
	}
	mem.whole = true
	if c := draw(mem, []api.MetricValue{at(0, 3)}, from, from.Add(time.Hour), time.Minute); c.Limit == "" {
		t.Error("the machine's own size is not in view")
	}
	if got := bytesOf(niceBytes(850 << 20)); got != "1 GB" {
		t.Errorf("an axis ends at %s", got)
	}
	for v, want := range map[float64]string{0: "0 B", 999: "999 B", 1536: "1.5 kB", 3.5 * (1 << 30): "3.5 GB", 2000 * (1 << 30): "2000 GB"} {
		if got := bytesOf(v); got != want {
			t.Errorf("%v: %s, want %s", v, got, want)
		}
	}
}
