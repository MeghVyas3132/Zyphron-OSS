package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/upgrade"
)

type updateRig struct {
	*Updates
	now      time.Time
	latest   string
	launched []string
	busy     string
}

func updatesFor(t *testing.T) *updateRig {
	dir := t.TempDir()
	r := &updateRig{now: time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC), latest: "0.4.0"}
	r.Updates = &Updates{Dir: dir, Path: filepath.Join(dir, "updates.json"), Version: "0.3.0", Now: func() time.Time { return r.now },
		Latest: func(context.Context, string) (upgrade.Build, error) {
			if r.latest == "" {
				return upgrade.Build{}, errors.New("no network")
			}
			return upgrade.Build{Version: r.latest, Dir: "v" + r.latest}, nil
		},
		Launch: func(_ context.Context, b upgrade.Build) error { r.launched = append(r.launched, b.Version); return nil },
		Busy:   func() string { return r.busy }}
	return r
}

func (r *updateRig) ask(t *testing.T, q plan.UpdateAsk) plan.UpdateStatus {
	t.Helper()
	st, err := r.Ask(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// journal is what the updater leaves behind.
func (r *updateRig) journal(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(r.Dir, "update.json"), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUpdatesAreToldAndInstalledWhenAsked(t *testing.T) {
	r := updatesFor(t)
	if st := r.ask(t, plan.UpdateAsk{}); st.Available != "0.4.0" || st.Mode != plan.UpdateTell || st.Channel != upgrade.Stable {
		t.Fatalf("%+v", st)
	}
	if evs := r.Tick(t.Context()); len(evs) != 1 || evs[0].Kind != KindUpdateAvailable {
		t.Fatal(evs)
	}
	if evs := r.Tick(t.Context()); len(evs) != 0 || len(r.launched) != 0 {
		t.Fatal("told twice, or installed unasked", evs, r.launched)
	}
	r.busy = "a backup is running"
	if st := r.ask(t, plan.UpdateAsk{Install: true}); !st.Waiting || st.Busy == "" {
		t.Fatalf("%+v", st)
	}
	r.Tick(t.Context())
	if len(r.launched) != 0 {
		t.Fatal("cut the backup off")
	}
	r.busy = ""
	r.Tick(t.Context())
	r.Tick(t.Context())
	if len(r.launched) != 1 {
		t.Fatal(r.launched)
	}
	if st := r.ask(t, plan.UpdateAsk{}); st.Installing != "0.4.0" || st.Waiting {
		t.Fatalf("%+v", st)
	}
	r.journal(t, `{"build":{"version":"0.4.0"},"from":"0.3.0","step":"check"}`)
	if _, err := r.Ask(t.Context(), plan.UpdateAsk{Install: true}); err == nil {
		t.Fatal("two updates at once")
	}
	r.journal(t, `{"build":{"version":"0.4.0"},"from":"0.3.0","step":"done","started":"2027-01-02T12:00:00Z","ended":"2027-01-02T12:01:00Z"}`)
	r.Version = "0.4.0"
	if evs := r.Tick(t.Context()); len(evs) != 1 || evs[0].Kind != KindUpdated {
		t.Fatal(evs)
	}
	if evs := r.Tick(t.Context()); len(evs) != 0 {
		t.Fatal("told twice", evs)
	}
	if _, err := r.Ask(t.Context(), plan.UpdateAsk{Install: true}); err == nil {
		t.Fatal("installed what runs already")
	}
}

func TestAVersionThatDidNotWorkIsNotTriedAgainByItself(t *testing.T) {
	r := updatesFor(t)
	r.ask(t, plan.UpdateAsk{Policy: &plan.UpdatePolicy{Channel: "stable", Mode: plan.UpdateAlways}})
	r.Tick(t.Context())
	r.journal(t, `{"build":{"version":"0.4.0"},"from":"0.3.0","step":"failed","why":"exit 1","touched":true,"ended":"2027-01-02T12:01:00Z"}`)
	r.now = r.now.Add(time.Hour)
	if evs := r.Tick(t.Context()); len(evs) != 1 || evs[0].Kind != KindUpdateFailed || len(r.launched) != 1 {
		t.Fatal(evs, r.launched)
	}
	if st := r.ask(t, plan.UpdateAsk{}); st.Last == nil || st.Last.OK || st.Last.Why != "exit 1" {
		t.Fatalf("%+v", st)
	}
	r.latest = "0.4.1"
	r.ask(t, plan.UpdateAsk{Check: true})
	r.Tick(t.Context())
	if len(r.launched) != 2 || r.launched[1] != "0.4.1" {
		t.Fatal("the next version is tried", r.launched)
	}
}

func TestAnUpdateNobodyCarriesOnIsRevived(t *testing.T) {
	r := updatesFor(t)
	revived := 0
	r.Revive = func(context.Context) error { revived++; return nil }
	r.journal(t, `{"build":{"version":"0.4.0"},"from":"0.3.0","step":"check"}`)
	for range 5 { // over two minutes
		r.Tick(t.Context())
		r.now = r.now.Add(30 * time.Second)
	}
	if revived != 1 {
		t.Fatal(revived)
	}
}

func TestUpdateWindow(t *testing.T) {
	r := updatesFor(t)
	r.load()
	r.st.UpdatePolicy = plan.UpdatePolicy{Mode: plan.UpdateWindow, At: "23:30", Zone: "Europe/Paris"} // 22:30 UTC in winter
	for at, want := range map[string]bool{"22:29": false, "22:30": true, "23:59": true, "00:29": true, "00:30": false, "12:00": false} {
		c, _ := time.Parse("15:04", at)
		if got := r.due(time.Date(2027, 1, 2, c.Hour(), c.Minute(), 0, 0, time.UTC)); got != want {
			t.Errorf("%s: %v", at, got)
		}
	}
	for _, p := range []plan.UpdatePolicy{{Channel: "x", Mode: "tell"}, {Channel: "beta", Mode: "x"}, {Channel: "beta", Mode: "window", At: "25:00"}, {Channel: "beta", Mode: "window", At: "03:00", Zone: "Mars/X"}} {
		if _, err := r.Ask(t.Context(), plan.UpdateAsk{Policy: &p}); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}

func TestLooksForVersionsFail(t *testing.T) {
	r := updatesFor(t)
	r.latest = ""
	if st := r.ask(t, plan.UpdateAsk{}); st.Trouble == "" || st.Available != "" {
		t.Fatalf("%+v", st)
	}
	r.Unable = "this is a development build"
	if _, err := r.Ask(t.Context(), plan.UpdateAsk{Install: true}); err == nil {
		t.Fatal("installed anyway")
	}
}

// The owner went back on purpose: the version left is not brought back by
// itself, the one after it is.
func TestADowngradeIsNotUndone(t *testing.T) {
	r := updatesFor(t)
	r.ask(t, plan.UpdateAsk{Policy: &plan.UpdatePolicy{Channel: "stable", Mode: plan.UpdateAlways}})
	r.Tick(t.Context())
	r.journal(t, `{"build":{"version":"0.4.0"},"from":"0.3.0","step":"done","touched":true,"ended":"2027-01-02T12:01:00Z"}`)
	agent := func(version string) {
		r.now = r.now.Add(10 * time.Minute)
		old := r.Updates
		r.Updates = &Updates{Dir: old.Dir, Path: old.Path, Version: version, Latest: old.Latest, Launch: old.Launch, Busy: old.Busy, Now: old.Now}
		r.Tick(t.Context())
	}
	agent("0.4.0")
	agent("0.3.0")
	if len(r.launched) != 1 {
		t.Fatal("installed again", r.launched)
	}
	r.latest = "0.4.1"
	r.ask(t, plan.UpdateAsk{Check: true})
	r.Tick(t.Context())
	if len(r.launched) != 2 || r.launched[1] != "0.4.1" {
		t.Fatal(r.launched)
	}
}

// A download that fails changed nothing: it is tried again, but not at once.
func TestAFailedDownloadIsTriedAgainLater(t *testing.T) {
	r := updatesFor(t)
	r.ask(t, plan.UpdateAsk{Policy: &plan.UpdatePolicy{Channel: "stable", Mode: plan.UpdateAlways}})
	pass := func(d time.Duration) (failures int) {
		for end := r.now.Add(d); r.now.Before(end); r.now = r.now.Add(5 * time.Minute) {
			r.ask(t, plan.UpdateAsk{Check: true}) // it looks beside the loop otherwise
			n := len(r.launched)
			for _, e := range r.Tick(t.Context()) {
				if e.Kind == KindUpdateFailed {
					failures++
				}
			}
			if len(r.launched) > n {
				r.journal(t, `{"build":{"version":"0.4.0"},"from":"0.3.0","step":"failed","why":"no network","ended":"`+r.now.Format(time.RFC3339)+`"}`)
			}
		}
		return failures
	}
	if n := pass(30 * time.Minute); n != 1 || len(r.launched) != 1 {
		t.Fatalf("%d failures within half an hour, %v", n, r.launched)
	}
	pass(time.Hour)
	if len(r.launched) != 2 {
		t.Fatalf("not tried again after an hour: %v", r.launched)
	}
	pass(72 * time.Hour)
	if n := len(r.launched); n < 4 || n > 5 {
		t.Fatalf("%d tries in three days", n)
	}
	// The next version does not wait for this one, and the owner for nothing.
	n := len(r.launched)
	r.ask(t, plan.UpdateAsk{Install: true})
	r.Tick(t.Context())
	if len(r.launched) != n+1 {
		t.Fatal("the owner had to wait")
	}
	r.latest = "0.4.1"
	r.now = r.now.Add(5 * time.Minute)
	r.ask(t, plan.UpdateAsk{Check: true})
	r.Tick(t.Context())
	if len(r.launched) != n+2 || r.launched[n+1] != "0.4.1" {
		t.Fatal(r.launched)
	}
}

// The updater waits for what the agent says it is doing.
func TestTheAgentSaysWhatItIsDoing(t *testing.T) {
	u := &Updates{Dir: t.TempDir(), Version: "0.3.0", Busy: func() string { return "a backup is running" }}
	u.Passed([]string{"shop/web"}, false)
	u.Passed(nil, true)
	var a upgrade.Alive
	if err := loadJSON(filepath.Join(u.Dir, "alive.json"), &a); err != nil || a.Busy != "a backup is running" || len(a.Errors) != 1 || a.Synced.IsZero() {
		t.Fatalf("%+v %v", a, err)
	}
}
