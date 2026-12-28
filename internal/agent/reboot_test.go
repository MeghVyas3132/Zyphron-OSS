package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

type machineRig struct {
	*Rebooter
	rt      *runtime.Fake
	now     time.Time
	boot    string
	busy    string
	reboots int
	err     error
}

func newMachineRig(t *testing.T) *machineRig {
	m := &machineRig{rt: runtime.NewFake(), now: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC), boot: "one"}
	m.Rebooter = m.agent(t.TempDir() + "/reboot.json")
	m.rt.AddInspected(runtime.Inspected{Name: "web", Running: true, Restart: "unless-stopped", Labels: map[string]string{runtime.LabelManaged: "true"}})
	m.rt.AddInspected(runtime.Inspected{Name: "db", Running: true, Restart: "always"})
	m.rt.AddInspected(runtime.Inspected{Name: "handmade", Running: true, Restart: "no"})
	m.rt.AddInspected(runtime.Inspected{Name: "off", Running: false, Restart: "no"})
	return m
}

func (m *machineRig) agent(state string) *Rebooter {
	return &Rebooter{RT: m.rt, StatePath: state, Now: func() time.Time { return m.now }, BootID: func() string { return m.boot },
		Needed: func() bool { return true }, Busy: func() string { return m.busy },
		Reboot: func(context.Context) error { m.reboots++; return m.err }}
}

func (m *machineRig) after(t *testing.T, d time.Duration) string {
	t.Helper()
	m.now = m.now.Add(d)
	return said(m.Tick(t.Context()))
}

func said(evs []release.Event) string {
	if len(evs) == 0 {
		return ""
	}
	return evs[0].Kind + ": " + evs[0].Message
}

func (m *machineRig) id(name string) string {
	cs, _ := m.rt.List(context.Background())
	for _, o := range cs {
		if o.Name == name {
			return o.ID
		}
	}
	return ""
}

func TestPlannedReboot(t *testing.T) {
	m := newMachineRig(t)
	if got := m.after(t, 0); got != "" || m.reboots != 0 {
		t.Fatal("restarted without being asked")
	}
	st, err := m.Ask(t.Context(), plan.RebootAsk{At: m.now.Add(time.Hour)})
	if err != nil || !st.Needed || !st.At.Equal(m.now.Add(time.Hour)) || strings.Join(st.Alone, " ") != "handmade" {
		t.Fatalf("%+v %v", st, err)
	}
	if m.after(t, 59*time.Minute); m.reboots != 0 {
		t.Fatal("too early")
	}
	m.busy = "a backup runs"
	if m.after(t, 10*time.Minute); m.reboots != 0 {
		t.Fatal("cut a backup off")
	}
	m.busy = ""
	if got := m.after(t, time.Minute); got != "" || m.reboots != 1 {
		t.Fatalf("%q, %d", got, m.reboots)
	}
	if m.after(t, 10*time.Second); m.reboots != 1 {
		t.Fatal("told twice")
	}
	if _, err := m.Ask(t.Context(), plan.RebootAsk{Cancel: true}); err == nil {
		t.Fatal("cancelled a restart under way")
	}

	// The machine comes back; a new agent finds the note.
	m.boot = "two"
	for _, n := range []string{"web", "handmade"} {
		_ = m.rt.Stop(t.Context(), m.id(n), 0)
	}
	m.Rebooter = m.agent(m.StatePath)
	if got := m.after(t, 50*time.Second); got != "" {
		t.Fatal(got)
	}
	if got := m.after(t, 50*time.Second); got != "" {
		t.Fatal(got)
	}
	if o, _ := m.rt.Get(m.id("handmade")); !o.Running {
		t.Fatal("what ran before was not started")
	}
	if o, _ := m.rt.Get(m.id("off")); o.Running {
		t.Fatal("started what did not run")
	}
	_ = m.rt.Start(t.Context(), m.id("web"))
	if got := m.after(t, 10*time.Second); !strings.HasPrefix(got, KindRebooted) || !strings.Contains(got, "all 3 containers") || !strings.Contains(got, "about 1m0s") {
		t.Fatal(got)
	}
	if got := m.after(t, 24*time.Hour); got != "" || m.reboots != 1 {
		t.Fatalf("%q, %d restarts", got, m.reboots)
	}
}

func TestRebootThatGoesWrong(t *testing.T) {
	for name, c := range map[string]struct {
		do   func(m *machineRig) string
		want string
	}{
		"refused":         {func(m *machineRig) string { m.err = errors.New("no systemd"); return m.after(t, time.Second) }, "no systemd"},
		"nothing happens": {func(m *machineRig) string { m.after(t, time.Second); return m.after(t, 6*time.Minute) }, "did not. Nothing was stopped"},
		"busy for ever": {func(m *machineRig) string {
			m.busy = "a release runs"
			m.after(t, time.Hour)
			return m.after(t, 2*time.Hour)
		}, "a release runs"},
		"agent away": {func(m *machineRig) string { return m.after(t, 9*time.Hour) }, "not happen in time"},
		"one stays down": {func(m *machineRig) string {
			m.after(t, time.Second)
			m.boot = "two"
			_ = m.rt.Stop(t.Context(), m.id("web"), 0)
			m.after(t, time.Minute)
			return m.after(t, 6*time.Minute)
		}, "do not run again: web"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMachineRig(t)
			if _, err := m.Ask(t.Context(), plan.RebootAsk{At: m.now}); err != nil {
				t.Fatal(err)
			}
			if got := c.do(m); !strings.HasPrefix(got, KindRebootFailed) || !strings.Contains(got, c.want) {
				t.Fatal(got)
			}
			before := m.reboots
			if got := m.after(t, time.Hour); got != "" || m.reboots != before {
				t.Fatalf("not over: %q", got)
			}
		})
	}
	m := newMachineRig(t)
	if _, err := m.Ask(t.Context(), plan.RebootAsk{At: m.now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if st, err := m.Ask(t.Context(), plan.RebootAsk{Cancel: true}); err != nil || !st.At.IsZero() {
		t.Fatalf("%+v %v", st, err)
	}
	if m.after(t, 2*time.Hour); m.reboots != 0 {
		t.Fatal("restarted after it was cancelled")
	}
}
