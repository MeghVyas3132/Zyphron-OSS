//go:build integration

package db

import (
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestMetricsHistory(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Hour).Add(30 * time.Minute)
	start := now.Truncate(time.Hour).Add(-2 * time.Hour)
	var ps []plan.MetricPoint
	for i := range 120 {
		ps = append(ps, plan.MetricPoint{At: start.Add(time.Duration(i) * time.Minute), Subject: "s/shop-web", CPU: float64(i%2) * 0.5, CPUMax: float64(i) / 100,
			Mem: 100, MemMax: int64(i), Requests: 10, Errors: 1, Latency: []int{1, 2, 3 + i%2*4}, Copies: 1})
	}
	ps = append(ps, plan.MetricPoint{At: start, Subject: "host", CPU: 1})
	for range 2 { // sent twice, stored once
		if err := d.PutMetrics(ctx, ps); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.Metrics(ctx, "s/shop-web", start, now, 15*time.Minute)
	if err != nil || len(got) != 8 {
		t.Fatalf("%d steps, %v", len(got), err)
	}
	if p := got[0]; !p.At.Equal(start) || p.Requests != 150 || p.Errors != 15 || p.Mem != 100 || p.MemMax != 14 || len(p.Latency) != 3 || p.Latency[0] != 15 || p.Latency[2] != 45+7*4 {
		t.Fatalf("first step %+v", p)
	}

	// Hours, added up twice, and once more after a late minute.
	for range 2 {
		if err := d.RollMetrics(ctx, start, now); err != nil {
			t.Fatal(err)
		}
	}
	late := plan.MetricPoint{At: start.Add(-time.Minute), Subject: "s/shop-web", Requests: 7}
	if err := d.PutMetrics(ctx, []plan.MetricPoint{late}); err != nil {
		t.Fatal(err)
	}
	if err := d.RollMetrics(ctx, now, now); err != nil { // from the late minute on, whatever is asked
		t.Fatal(err)
	}
	hours, err := d.Metrics(ctx, "s/shop-web", start.Add(-time.Hour), now, time.Hour)
	if err != nil || len(hours) != 3 || hours[0].Requests != 7 || hours[1].Requests != 600 || hours[1].CPU < 0.24 || hours[1].CPU > 0.26 || hours[1].Latency[1] != 120 {
		t.Fatalf("hours %+v, %v", hours, err)
	}

	// Minutes go after a week; the hours stay, also when added up again then.
	if _, err := d.Prune(ctx, now.Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := d.RollMetrics(ctx, start, now.Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ms, _ := d.Metrics(ctx, "s/shop-web", start, now, time.Minute); len(ms) != 0 {
		t.Fatalf("%d minutes left", len(ms))
	}
	if hs, _ := d.Metrics(ctx, "s/shop-web", start, now, time.Hour); len(hs) != 2 || hs[0].Requests != 600 {
		t.Fatalf("hours after a week %+v", hs)
	}
}
