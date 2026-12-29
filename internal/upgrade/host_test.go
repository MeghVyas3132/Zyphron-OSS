package upgrade

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// systemdHost is a Systemd on a machine whose agent, version runs, looks at the
// server every few milliseconds and says what say makes of it. There is no
// server unit.
func systemdHost(t *testing.T, say func(a *Alive)) *Systemd {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
case "$*" in
  *zyphron-server*) exit 1 ;;
  *NRestarts*) echo 0 ;;
  *InvocationID*) echo abc ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil { //nolint:gosec // an executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	dir := t.TempDir()
	h := &Systemd{Dir: dir, AlivePath: filepath.Join(dir, "alive.json"), Hold: 10 * time.Millisecond, Patience: 5 * time.Second,
		Tick: time.Millisecond, Log: slog.New(slog.DiscardHandler)}
	pass := func() {
		a := Alive{At: time.Now()}
		say(&a)
		b, _ := json.Marshal(a)
		if err := writeFile(h.AlivePath, b, 0o600); err != nil {
			t.Error(err)
		}
	}
	pass()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			time.Sleep(2 * time.Millisecond)
			pass()
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return h
}

// An app that was broken before the update is not the new version's fault, also
// not to the run that goes on after a power cut.
func TestTroubleFromBeforeSurvivesAPowerCut(t *testing.T) {
	h := systemdHost(t, func(a *Alive) { a.Version, a.Errors = "0.4.0", []string{"shop/web"} })
	if err := h.Idle(t.Context()); err != nil {
		t.Fatal(err)
	}
	again := &Systemd{Dir: h.Dir, AlivePath: h.AlivePath, Hold: h.Hold, Tick: h.Tick, Log: h.Log}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := again.Proven(ctx, "0.4.0"); err != nil {
		t.Fatal(err)
	}
}

// An app that breaks while the update runs sends the new version back, once. The
// old one has the same trouble, which must not restart it for ever.
func TestTroubleOfAnAppEndsTheWayBack(t *testing.T) {
	u, m := setup(t)
	h := systemdHost(t, func(a *Alive) { a.Version, a.Errors = "0.3.0", []string{"shop/web"} })
	u.Host, u.Patience = h, 2*time.Second
	j := Journal{Build: next, From: "0.3.0", Step: StepBack, Why: "it did not work"}
	for path, b := range map[string]string{u.staged(): "0.4.0", u.old(): "0.3.0"} {
		if err := os.MkdirAll(u.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeFile(path, []byte(b), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.write(u.Dir); err != nil {
		t.Fatal(err)
	}
	_ = u.Run(t.Context(), Build{})
	j, err := ReadJournal(u.Dir)
	if err != nil || j.Step != StepFailed || !strings.Contains(j.Why, "it did not work") || !strings.Contains(j.Why, "shop/web") {
		t.Fatalf("%+v %v", j, err)
	}
	if b, _ := os.ReadFile(m.binary); string(b) != "0.3.0" {
		t.Fatalf("installed %s", b)
	}
}

// The agent began a backup after it had started the update.
func TestIdleWaitsForTheAgent(t *testing.T) {
	var busy atomic.Bool
	busy.Store(true)
	h := systemdHost(t, func(a *Alive) {
		if busy.Load() {
			a.Busy = "a backup is running"
		}
	})
	begun, long := time.Now(), 100*time.Millisecond
	time.AfterFunc(long, func() { busy.Store(false) })
	if err := h.Idle(t.Context()); err != nil || time.Since(begun) < long {
		t.Fatalf("%v after %s", err, time.Since(begun))
	}
	busy.Store(true) // it never ends
	for end := time.Now().Add(10 * time.Second); h.agentBusy(time.Time{}) != "a backup is running"; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the agent never said so")
		}
	}
	h.Patience = 20 * time.Millisecond
	if err := h.Idle(t.Context()); err == nil || !strings.Contains(err.Error(), "a backup is running") {
		t.Fatal(err)
	}
	// An agent that never wrote anything, or stopped long ago, is not waited for.
	if got := (&Systemd{AlivePath: filepath.Join(t.TempDir(), "none")}).agentBusy(time.Now()); got != "" {
		t.Fatal(got)
	}
	old, _ := json.Marshal(Alive{Busy: "a backup is running", At: time.Now().Add(-time.Hour)})
	dead := &Systemd{AlivePath: filepath.Join(t.TempDir(), "alive.json")}
	if err := os.WriteFile(dead.AlivePath, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := dead.agentBusy(time.Now().Add(-agentQuiet)); got != "" {
		t.Fatal(got)
	}
	if got := dead.agentBusy(time.Now()); got == "" {
		t.Fatal("did not wait for its next pass")
	}
}
