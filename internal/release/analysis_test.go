package release

import (
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func stats(req, errs int, p95 time.Duration) metrics.Stats {
	s := metrics.Stats{Requests: req, Errors5xx: errs, P95: p95}
	if req > 0 {
		s.ErrorRate = float64(errs) / float64(req)
	}
	return s
}

func TestJudge(t *testing.T) {
	pol := plan.DefaultReleasePolicy()
	ms := time.Millisecond
	stable := stats(1000, 1, 200*ms) // 0.1 % 5xx, p95 200 ms
	cases := []struct {
		name      string
		stable    metrics.Stats
		candidate metrics.Stats
		waited    time.Duration
		want      string
		reason    []string
	}{
		{"healthy", stable, stats(200, 0, 210*ms), time.Minute, Continue, nil},
		{"5xx above absolute and relative", stats(1000, 3, 200*ms), stats(200, 9, 200*ms), time.Minute, Breach,
			[]string{"4.5%", "limit is 1.0%"}},
		{"5xx above twice the old version's", stats(1000, 20, 200*ms), stats(200, 9, 200*ms), time.Minute, Breach,
			[]string{"4.5%", "4.0% (2 times the old version's 2.0%)"}},
		{"5xx 0.8% under the 1% floor", stable, stats(1000, 8, 200*ms), time.Minute, Continue, nil},
		{"p95 1.6x + 150ms", stable, stats(200, 0, 470*ms), time.Minute, Breach, []string{"470ms", "400ms"}},
		{"p95 1.4x", stable, stats(200, 0, 280*ms), time.Minute, Continue, nil},
		{"low traffic waits", stable, stats(10, 0, 200*ms), 5 * time.Minute, Wait, []string{"10"}},
		{"low traffic promotes on health", stable, stats(10, 0, 200*ms), 10 * time.Minute, PromoteOnHealth,
			[]string{"10 requests", "health checks"}},
		{"stable idle: absolute 5xx only", stats(0, 0, 0), stats(200, 1, 5*time.Second), time.Minute, Continue, nil},
		{"stable idle: absolute 5xx breach", stats(0, 0, 0), stats(200, 4, 10*ms), time.Minute, Breach, []string{"2.0%", "1.0%"}},
		// Not in the plan's table: a candidate failing every request must not wait
		// out the low-traffic limit and then be promoted on health.
		{"low traffic but already certain breach", stable, stats(10, 10, 10*ms), time.Second, Breach, []string{"10 of the first 10"}},
		{"one early 5xx is not a certain breach", stable, stats(10, 1, 10*ms), time.Second, Wait, nil},
		{"low traffic, limit reached, errors over limit", stable, stats(10, 1, 10*ms), 10 * time.Minute, Breach, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Judge(pol, tc.stable, tc.candidate, tc.waited)
			if v.Decision != tc.want {
				t.Fatalf("decision = %s (%s), want %s", v.Decision, v.Reason, tc.want)
			}
			for _, r := range tc.reason {
				if !strings.Contains(v.Reason, r) {
					t.Errorf("reason %q lacks %q", v.Reason, r)
				}
			}
			if v.Reason == "" {
				t.Error("empty reason")
			}
		})
	}
}
