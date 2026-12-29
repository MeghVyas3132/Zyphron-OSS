package resources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeHost struct {
	total, avail uint64
	disk         map[string][2]uint64 // free, total
	cpu          float64
}

func (f *fakeHost) Memory() (uint64, uint64, error) { return f.total, f.avail, nil }
func (f *fakeHost) DiskFree(p string) (uint64, uint64, error) {
	d := f.disk[p]
	return d[0], d[1], nil
}
func (f *fakeHost) CPUPressure() (float64, error) { return f.cpu, nil }

const gb = uint64(1) << 30

func healthy() *fakeHost {
	return &fakeHost{total: 24 * gb, avail: 12 * gb, disk: map[string][2]uint64{"/": {100 * gb, 200 * gb}}}
}

func kinds(evs []string) string { return strings.Join(evs, ",") }

func check(p *Pressure, at time.Time) []string {
	var k []string
	for _, e := range p.Check(at) {
		k = append(k, e.Kind)
	}
	return k
}

func TestMemoryLowAfterHold(t *testing.T) {
	h := healthy()
	p := &Pressure{Host: h, Paths: []string{"/"}, Hold: 15 * time.Minute}
	h.avail = 2 * gb // 8 %
	if got := check(p, t0); len(got) != 0 {
		t.Fatalf("at once: %v", got)
	}
	if got := check(p, t0.Add(14*time.Minute)); len(got) != 0 {
		t.Fatalf("after 14 min: %v", got)
	}
	got := p.Check(t0.Add(15 * time.Minute))
	if len(got) != 1 || got[0].Kind != KindMemoryLow || !strings.Contains(got[0].Message, "2.0 GB") {
		t.Fatalf("after 15 min: %+v", got)
	}
	if got := check(p, t0.Add(20*time.Minute)); len(got) != 0 {
		t.Fatalf("sent again: %v", got)
	}
	// A dip that recovers inside the hold sends nothing.
	h2 := healthy()
	p2 := &Pressure{Host: h2, Hold: 15 * time.Minute}
	h2.avail = gb
	check(p2, t0)
	h2.avail = 12 * gb
	check(p2, t0.Add(5*time.Minute))
	h2.avail = gb
	if got := check(p2, t0.Add(16*time.Minute)); len(got) != 0 {
		t.Fatalf("hold restarted after recovery: %v", got)
	}
}

func TestResolvedOnce(t *testing.T) {
	h := healthy()
	p := &Pressure{Host: h, Hold: 15 * time.Minute}
	h.avail = gb
	check(p, t0)
	check(p, t0.Add(15*time.Minute))
	h.avail = 12 * gb
	if got := check(p, t0.Add(16*time.Minute)); len(got) != 0 {
		t.Fatalf("one good reading resolved it: %v", got)
	}
	h.avail = gb // to and fro: neither over nor new
	if got := check(p, t0.Add(20*time.Minute)); len(got) != 0 {
		t.Fatalf("hovering: %v", got)
	}
	h.avail = 12 * gb
	check(p, t0.Add(21*time.Minute))
	if got := check(p, t0.Add(36*time.Minute)); kinds(got) != KindMemoryLow+".resolved" {
		t.Fatalf("resolved: %v", got)
	}
	if got := check(p, t0.Add(37*time.Minute)); len(got) != 0 {
		t.Fatalf("resolved twice: %v", got)
	}
}

func TestDiskLowNamesThePath(t *testing.T) {
	h := healthy()
	h.disk["/var/lib/docker"] = [2]uint64{5 * gb, 100 * gb}
	p := &Pressure{Host: h, Paths: []string{"/", "/var/lib/docker"}, Hold: 15 * time.Minute}
	check(p, t0)
	got := p.Check(t0.Add(15 * time.Minute))
	if len(got) != 1 || got[0].Kind != KindDiskLow || !strings.Contains(got[0].Message, "/var/lib/docker") ||
		got[0].Service != "host" {
		t.Fatalf("%+v", got)
	}
}

func TestCPUPressure(t *testing.T) {
	h := healthy()
	h.cpu = 72.5
	p := &Pressure{Host: h, Hold: 15 * time.Minute}
	check(p, t0)
	if got := check(p, t0.Add(15*time.Minute)); kinds(got) != KindCPUPressure {
		t.Fatalf("%v", got)
	}
}

func TestProcHostReadsFixtures(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		"proc/meminfo":      "MemTotal:       24576000 kB\nMemFree:         1000000 kB\nMemAvailable:    3145728 kB\n",
		"proc/pressure/cpu": "some avg10=12.50 avg60=33.25 avg300=10.00 total=123\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := ProcHost{Root: root}
	total, avail, err := h.Memory()
	if err != nil || total != 24576000*1024 || avail != 3145728*1024 {
		t.Fatalf("memory %d %d %v", total, avail, err)
	}
	if cpu, err := h.CPUPressure(); err != nil || cpu != 33.25 {
		t.Fatalf("cpu %v %v", cpu, err)
	}
	if free, total, err := h.DiskFree(root); err != nil || total == 0 || free > total {
		t.Fatalf("disk %d/%d %v", free, total, err)
	}
}

func TestReadForTheDashboard(t *testing.T) {
	h := healthy()
	h.cpu = 12
	got := (&Pressure{Host: h, Paths: []string{"/", "/missing"}}).Read()
	if got == nil || got.MemoryTotal != 24*gb || got.MemoryAvailable != 12*gb || got.CPUPressure != 12 ||
		len(got.Disks) != 1 || got.Disks[0].Total != 200*gb || got.Disks[0].Free != 100*gb {
		t.Fatalf("read %+v", got)
	}
}
