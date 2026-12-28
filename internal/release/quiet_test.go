package release

import (
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// A site nobody visits right now still finds out that its new version is broken.
func TestQuietSitesGetTestRequests(t *testing.T) {
	for name, c := range map[string]struct {
		old, new int
		passes   int
		back     bool
	}{
		"only the new version fails": {200, 500, 3, true},
		"it does not answer":         {200, 0, 3, true},
		"both fail":                  {500, 500, 6, false},
		"twice is not enough":        {200, 500, 2, false},
		"a missing page is no crash": {200, 404, 6, false},
	} {
		h, s := deployed(t, plan.StrategyCanary, 1)
		pr := &fakeProber{status: map[string]int{}}
		h.m.Probe = pr
		s.Candidate = &plan.Version{ReleaseID: "r2", Container: plan.Container{Image: "web:2"}}
		h.until(s, KindStep)
		pr.status = map[string]int{"r1": c.old, "r2": c.new}
		for range c.passes {
			h.clock.Advance(2 * time.Second)
			h.step(s)
		}
		pr.status = nil // it answers again
		h.step(s)
		if h.has(KindRolledBack) != c.back {
			t.Errorf("%s: rolled back %v, want %v (%v)", name, !c.back, c.back, h.kinds())
		} else if c.back && !strings.Contains(h.event(KindRolledBack).Message, "test requests") {
			t.Errorf("%s: %s", name, h.event(KindRolledBack).Message)
		}
	}
}
