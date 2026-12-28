package agent

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

func TestPresence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presence.json")
	now, boot, planned := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), "one", false
	start := func() *Presence {
		return &Presence{Path: path, Planned: func() bool { return planned }, Now: func() time.Time { return now }, BootID: func() string { return boot }}
	}
	quiet := func(evs []release.Event) {
		t.Helper()
		if len(evs) != 0 {
			t.Fatalf("said %+v", evs)
		}
	}
	p := start()
	quiet(p.Tick()) // the very first time there is nothing to compare with
	now = now.Add(time.Minute)
	quiet(p.Tick())
	now = now.Add(10 * time.Second)
	quiet(p.Tick()) // not written every time
	now = now.Add(5 * time.Minute)
	quiet(start().Tick()) // only the agent was away
	seen := now

	now, boot = now.Add(7*time.Minute), "two"
	p = start()
	evs := p.Tick()
	if len(evs) != 2 || evs[0].Kind != KindServerOff || !evs[0].At.Equal(seen) || evs[1].Kind != KindServerOff+".resolved" || !evs[1].At.Equal(now) {
		t.Fatalf("%+v", evs)
	}
	if !evs[0].Notified || evs[1].Notified {
		t.Fatal("want one email, about the end")
	}
	quiet(p.Tick())
	quiet(start().Tick())

	now, boot, planned = now.Add(time.Minute), "three", true
	if evs := start().Tick(); len(evs) != 2 || !evs[0].Notified || !evs[1].Notified {
		t.Fatalf("a planned restart is still time away, without an email: %+v", evs)
	}
	boot = ""
	quiet(start().Tick())
}
