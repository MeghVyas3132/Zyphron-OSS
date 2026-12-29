// Package release runs releases on the agent: analysis rules and the release
// state machine (spec §7.4).
package release

import (
	"fmt"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Decisions of Judge.
const (
	Continue        = "continue"          // the candidate is as good as stable
	Wait            = "wait"              // too few requests to judge yet
	Breach          = "breach"            // roll back
	PromoteOnHealth = "promote-on-health" // waited long enough with too little traffic
)

// Verdict is Judge's decision and the numbers behind it.
type Verdict struct {
	Decision string
	Reason   string
}

// Judge compares the candidate's step window with stable's. A candidate breaches
// when its 5xx share exceeds max(MaxErrorRate, ErrorRateFactor × stable's) or its
// p95 exceeds P95Factor × stable's p95 + P95SlackMS. With stable idle, only the
// absolute 5xx limit applies; a single error never does. With fewer than MinSamples requests it waits up to
// LowTrafficWait, then promotes on health checks alone, unless the errors already
// seen make a breach certain.
func Judge(p plan.ReleasePolicy, stable, candidate metrics.Stats, waited time.Duration) Verdict {
	limit, limitText := p.MaxErrorRate, pct(p.MaxErrorRate)
	if rel := p.ErrorRateFactor * stable.ErrorRate; stable.Requests > 0 && rel > limit {
		limit, limitText = rel, fmt.Sprintf("%s (%g times the old version's %s)", pct(rel), p.ErrorRateFactor, pct(stable.ErrorRate))
	}

	if candidate.Requests < p.MinSamples {
		// Even if every further request a step needs (MinRequests) succeeded, the
		// rate would be over the limit: no need to wait.
		if need := max(p.MinSamples, p.MinRequests); need > 0 && float64(candidate.Errors5xx)/float64(need) > limit {
			return Verdict{Breach, fmt.Sprintf("%d of the first %d requests to the new version failed with a server error; of the %d a step needs, at most %s may",
				candidate.Errors5xx, candidate.Requests, need, limitText)}
		}
		if waited < p.LowTrafficWait.D() {
			return Verdict{Wait, fmt.Sprintf("%d of the %d requests needed after %s; waiting up to %s",
				candidate.Requests, p.MinSamples, waited.Round(time.Second), p.LowTrafficWait.D())}
		}
		if candidate.ErrorRate > limit {
			return Verdict{Breach, fmt.Sprintf("%s of requests to the new version failed with a server error, the limit is %s (%d requests, little traffic)",
				pct(candidate.ErrorRate), limitText, candidate.Requests)}
		}
		return Verdict{PromoteOnHealth, fmt.Sprintf("only %d requests in %s, fewer than %d: going on because its health checks pass",
			candidate.Requests, waited.Round(time.Second), p.MinSamples)}
	}

	if candidate.Errors5xx > 1 && candidate.ErrorRate > limit { // one error is noise
		return Verdict{Breach, fmt.Sprintf("%s of requests to the new version failed with a server error, the limit is %s (%d requests)",
			pct(candidate.ErrorRate), limitText, candidate.Requests)}
	}
	if stable.Requests > 0 && stable.P95 > 0 {
		maxP95 := time.Duration(p.P95Factor*float64(stable.P95)) + time.Duration(p.P95SlackMS)*time.Millisecond
		if candidate.P95 > maxP95 {
			return Verdict{Breach, fmt.Sprintf("95%% of requests to the new version took up to %s, the limit is %s (%g times the old version's %s, plus %d ms)",
				candidate.P95.Round(time.Millisecond), maxP95.Round(time.Millisecond), p.P95Factor,
				stable.P95.Round(time.Millisecond), p.P95SlackMS)}
		}
	}
	return Verdict{Continue, fmt.Sprintf("%s server errors (limit %s), 95%% answered within %s (old version: %s), %d requests",
		pct(candidate.ErrorRate), limitText, candidate.P95.Round(time.Millisecond),
		stable.P95.Round(time.Millisecond), candidate.Requests)}
}

func pct(f float64) string { return fmt.Sprintf("%.1f%%", f*100) }
