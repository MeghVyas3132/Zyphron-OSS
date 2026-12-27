package resources

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// keptHost adds the upkeep readings to fakeHost.
type keptHost struct {
	*fakeHost
	inodes   uint64
	reboot   bool
	security int
	units    []string
	synced   bool
	free     uint64
}

func (k *keptHost) DiskFree(string) (uint64, uint64, error)       { return k.free, 100 * gb, nil }
func (k *keptHost) Inodes(string) (uint64, uint64, error)         { return k.inodes, 1000, nil }
func (k *keptHost) RebootNeeded() bool                            { return k.reboot }
func (k *keptHost) SecurityUpdates() (int, bool)                  { return k.security, true }
func (k *keptHost) FailedUnits(context.Context) ([]string, error) { return k.units, nil }
func (k *keptHost) ClockSynced(context.Context) (bool, error)     { return k.synced, nil }

func over(p *Pressure, from time.Time, d time.Duration, each func(at time.Time)) []string {
	var out []string
	for at := from; at.Before(from.Add(d)); at = at.Add(10 * time.Minute) {
		if each != nil {
			each(at)
		}
		out = append(out, check(p, at)...)
	}
	return out
}

func TestUpkeep(t *testing.T) {
	h := &keptHost{fakeHost: healthy(), inodes: 500, synced: true, free: 60 * gb}
	path := filepath.Join(t.TempDir(), "host.json")
	p := &Pressure{Host: h, Paths: []string{"/a", "/b"}, StatePath: path} // one filesystem
	if got := over(p, t0, 30*time.Hour, nil); len(got) != 0 {
		t.Fatalf("healthy: %v", got)
	}
	h.inodes, h.reboot, h.synced, h.units, h.security = 10, true, false, []string{"foo.service"}, 3
	at := t0.Add(48 * time.Hour)
	got := over(p, at, 8*24*time.Hour, nil)
	slices.Sort(got)
	want := []string{KindClockUnsynced, KindInodesLow, KindRebootNeeded, KindSecurityUpdates, KindUnitFailed}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want each once: %v", got, want)
	}
	// After a restart of the agent nothing is said twice, and what is fixed closes.
	p = &Pressure{Host: h, Paths: p.Paths, StatePath: path}
	at = at.Add(9 * 24 * time.Hour)
	if got := over(p, at, time.Hour, nil); len(got) != 0 {
		t.Fatalf("again: %v", got)
	}
	h.inodes, h.reboot, h.synced, h.units, h.security = 500, false, true, nil, 0
	got = over(p, at.Add(2*time.Hour), time.Hour, nil)
	slices.Sort(got)
	for i := range want {
		want[i] += ".resolved"
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDiskFilling(t *testing.T) {
	h := &keptHost{fakeHost: healthy(), inodes: 500, synced: true, free: 60 * gb}
	p := &Pressure{Host: h, Paths: []string{"/a"}}
	// 1 GB an hour: 60 GB is gone in two and a half days.
	fill := func(at time.Time) { h.free = 60*gb - uint64(at.Sub(t0).Minutes())*gb/60 }
	if got := over(p, t0, 5*time.Hour, fill); len(got) != 0 {
		t.Fatalf("on five hours of samples: %v", got)
	}
	if got := over(p, t0.Add(5*time.Hour), 5*time.Hour, fill); !slices.Equal(got, []string{KindDiskFilling}) {
		t.Fatalf("got %v", got)
	}
	// A cleanup ends it.
	h.free = 80 * gb
	if got := over(p, t0.Add(11*time.Hour), 2*time.Hour, nil); !slices.Equal(got, []string{KindDiskFilling + ".resolved"}) {
		t.Fatalf("got %v", got)
	}
	// One big download is a step, not a trend.
	h.free = 60 * gb
	p = &Pressure{Host: h, Paths: []string{"/a"}}
	got := over(p, t0, 24*time.Hour, func(at time.Time) {
		if at.Sub(t0) > 2*time.Hour {
			h.free = 30 * gb
		}
	})
	if len(got) != 0 {
		t.Fatalf("a step was called a trend: %v", got)
	}
}

func TestProcHostUpkeepFiles(t *testing.T) {
	root := t.TempDir()
	h := ProcHost{Root: root}
	if h.RebootNeeded() {
		t.Error("no flag file, yet a reboot is needed")
	}
	if _, ok := h.SecurityUpdates(); ok {
		t.Error("a count without the file")
	}
	write := func(p, s string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o700)
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("run/reboot-required", "*** System restart required ***\n")
	if !h.RebootNeeded() {
		t.Error("flag file ignored")
	}
	for text, want := range map[string]int{
		"\n12 updates can be applied immediately.\n5 of these updates are standard security updates.\n": 5,
		"1 of these updates is a standard security update.\n":                                           1,
		"3 updates can be applied immediately.\n":                                                       0,
		"12 packages can be updated.\n4 updates are security updates.\n":                                4,
	} {
		write("var/lib/update-notifier/updates-available", text)
		if n, ok := h.SecurityUpdates(); !ok || n != want {
			t.Errorf("%q: got %d %v, want %d", text, n, ok, want)
		}
	}
}
