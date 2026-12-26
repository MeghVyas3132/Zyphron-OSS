package runtime

import (
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
)

func TestHealthyState(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	started := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339Nano) }
	for _, c := range []struct {
		name     string
		st       *container.State
		restarts int
		want     bool
	}{
		{"no state", nil, 0, false},
		{"stopped", &container.State{}, 0, false},
		{"just started, never crashed", &container.State{Running: true, StartedAt: started(time.Second)}, 0, true},
		{"restarting", &container.State{Running: true, Restarting: true, StartedAt: started(time.Hour)}, 3, false},
		{"in a restart loop", &container.State{Running: true, StartedAt: started(5 * time.Second)}, 4, false},
		{"crashed once, long recovered", &container.State{Running: true, StartedAt: started(time.Hour)}, 1, true},
		{"crashed, up exactly long enough", &container.State{Running: true, StartedAt: started(stableAfterRestart)}, 1, true},
		{"crashed, start time unreadable", &container.State{Running: true, StartedAt: "?"}, 1, false},
		{"check passes after a crash", &container.State{Running: true, StartedAt: started(time.Second),
			Health: &container.Health{Status: container.Healthy}}, 2, true},
		{"check fails", &container.State{Running: true, StartedAt: started(time.Hour),
			Health: &container.Health{Status: container.Unhealthy}}, 0, false},
	} {
		if got := healthyState(c.st, c.restarts, now); got != c.want {
			t.Errorf("%s: healthy %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLogLimits(t *testing.T) {
	lc := logLimits("json-file")
	if lc.Type != "json-file" || lc.Config["max-size"] == "" || lc.Config["max-file"] == "" {
		t.Fatalf("json-file logs grow without a limit: %+v", lc)
	}
	// Any other driver is the host owner's choice (local rotates itself).
	for _, d := range []string{"local", "journald", ""} {
		if lc := logLimits(d); lc.Type != "" || lc.Config != nil {
			t.Fatalf("%q: overridden with %+v", d, lc)
		}
	}
}
