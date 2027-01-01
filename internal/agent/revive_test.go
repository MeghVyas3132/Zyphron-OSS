package agent

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

type crashed struct{ *runtime.Fake }

func (crashed) Outages(context.Context) <-chan time.Time { return nil }

// A crash of Docker ends containers and leaves those with unless-stopped down,
// a database too. What somebody stopped before stays stopped.
func TestWhatACrashOfDockerEndedIsStartedAgain(t *testing.T) {
	f := runtime.NewFake()
	gone := time.Now()
	add := func(name, restart string, finished time.Time, labels map[string]string) string {
		return f.AddInspected(runtime.Inspected{Name: name, Image: name + ":1", Restart: restart, Finished: finished, Labels: labels})
	}
	after, before := gone.Add(time.Second), gone.Add(-time.Minute)
	want := map[string]bool{
		add("db", "unless-stopped", after, nil):                                                     true,
		add("proxy", "always", after, map[string]string{LabelManaged: "true", LabelSystem: "true"}): true,
		add("stopped-by-hand", "unless-stopped", before, nil):                                       false,
		add("one-off", "no", after, nil):                                                            false,
		add("old-version", "unless-stopped", after, map[string]string{LabelRelease: "r1"}):          false,
		add("job", "always", after, map[string]string{runtime.LabelJob: "true"}):                    false,
	}
	broken := add("broken", "always", after, nil)
	f.BreakContainer(broken)
	r := &reviver{rt: crashed{f}, log: slog.New(slog.DiscardHandler), every: time.Millisecond}
	evs := r.revive(context.Background(), gone)
	for id, run := range want {
		if o, _ := f.Get(id); o.Running != run {
			t.Errorf("%s: running = %v", o.Name, o.Running)
		}
	}
	if len(evs) != 1 || !strings.Contains(evs[0].Message, "db") || !strings.Contains(evs[0].Message, "do not start: broken") || strings.Contains(evs[0].Message, "by-hand") {
		t.Fatalf("events: %+v", evs)
	}
	if evs := r.revive(context.Background(), time.Now().Add(time.Hour)); len(evs) != 0 {
		t.Fatalf("nothing ended, yet: %+v", evs)
	}
}
