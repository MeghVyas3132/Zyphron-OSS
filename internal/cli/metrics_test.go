package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestSpark(t *testing.T) {
	if got := spark([]float64{0, 1, -1, 8, 4}, 60); got != "▁▂ █▅" {
		t.Errorf("%q", got)
	}
	if got := spark([]float64{0, 0}, 60); got != "▁▁" {
		t.Errorf("idle: %q", got)
	}
	if got := []rune(spark(make([]float64, 1441), 60)); len(got) > 60 {
		t.Errorf("%d marks", len(got))
	}
}

func TestPrintMetrics(t *testing.T) {
	var b strings.Builder
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	printMetrics(&b, "shop/web", at, at.Add(time.Hour), 15*time.Minute, []metricValue{
		{MetricPoint: plan.MetricPoint{At: at, CPU: 0.5, CPUMax: 1, Mem: 200 << 20, MemMax: 300 << 20, Requests: 30, Errors: 3, Restarts: 1}, P95: 80},
		{MetricPoint: plan.MetricPoint{At: at.Add(30 * time.Minute), CPU: 0.1, CPUMax: 0.2, Mem: 100 << 20, MemMax: 100 << 20}}})
	for _, want := range []string{"0.30 cores", "1.00 cores", "150 MB", "300 MB", "2/min", "80 ms", "Restarts: 1"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
}

func TestAverageLatencyLeavesOutQuietSteps(t *testing.T) {
	var b strings.Builder
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	var ps []metricValue
	for i := range 10 {
		ps = append(ps, metricValue{MetricPoint: plan.MetricPoint{At: at.Add(time.Duration(i) * time.Minute)}})
	}
	ps[3].Requests, ps[3].P95 = 30, 500
	ps[7].Requests, ps[7].P95 = 10, 100
	printMetrics(&b, "shop/web", at, at.Add(10*time.Minute), time.Minute, ps)
	if !strings.Contains(b.String(), "400 ms") {
		t.Errorf("want an average of 400 ms in\n%s", b.String())
	}
}
