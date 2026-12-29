package usage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// machine is a /proc and /sys in a directory.
type machine struct {
	t    *testing.T
	root string
}

func (m machine) write(path, text string) {
	m.t.Helper()
	p := filepath.Join(m.root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

func (m machine) dir(id string) string { return "sys/fs/cgroup/system.slice/docker-" + id + ".scope" }

func (m machine) container(id string, cpu float64, mem, net int64) {
	d := m.dir(id)
	m.write(d+"/cpu.stat", fmt.Sprintf("usage_usec %d\nuser_usec 1\nthrottled_usec %d\n", int64(cpu*1e6), int64(cpu*1e5)))
	m.write(d+"/memory.current", fmt.Sprintln(mem+1000))
	m.write(d+"/memory.stat", "anon 5\ninactive_file 1000\n")
	m.write(d+"/memory.max", "536870912\n")
	m.write(d+"/memory.events", "oom 0\noom_kill 0\n")
	m.write(d+"/io.stat", "8:0 rbytes=10 wbytes=20 rios=1\n8:16 rbytes=1 wbytes=2\n")
	m.write(d+"/cgroup.procs", "1"+id[:1]+"\n99\n")
	m.write("proc/1"+id[:1]+"/net/dev", fmt.Sprintf("Inter-| Receive\n face |bytes\n    lo: 9 9 9 9 9 9 9 9 9 9\n  eth0: %d 1 0 0 0 0 0 0 %d 1 0 0 0 0 0 0\n", net, 2*net))
}

func (m machine) host(busy int, avail int64) {
	m.write("proc/stat", fmt.Sprintf("cpu  %d 0 0 99999 500 0 0 0 0 0\ncpu0 1 1 1 1\n", busy))
	m.write("proc/meminfo", fmt.Sprintf("MemTotal: 1000 kB\nMemAvailable: %d kB\n", avail))
	m.write("proc/pressure/cpu", "some avg10=0.00 avg60=12.50 avg300=0.00 total=1\n")
}

func by(ps []plan.MetricPoint, subject string) *plan.MetricPoint {
	for _, p := range ps {
		if p.Subject == subject {
			return &p
		}
	}
	return nil
}

func TestRecorderAddsUpAMinute(t *testing.T) {
	m := machine{t, t.TempDir()}
	copyOf := func(id, name string) runtime.Observed {
		return runtime.Observed{ID: id, Name: name, Running: true, Labels: map[string]string{runtime.LabelManaged: "true",
			runtime.LabelService: "shop-web", runtime.LabelRelease: "r1"}}
	}
	list := []runtime.Observed{copyOf("2a", "shop-web-1"), copyOf("3b", "shop-web-2"), {ID: "4c", Name: "db", Running: true},
		{ID: "5d", Name: "off"}, {ID: "6e", Name: "job", Running: true, Labels: map[string]string{runtime.LabelJob: "x"}}}
	var failing error
	r := &Recorder{Root: m.root, List: func(context.Context) ([]runtime.Observed, error) { return list, failing }}
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	read := func(sec int) []plan.MetricPoint { return r.Read(t.Context(), at.Add(time.Duration(sec)*time.Second)) }

	m.host(1000, 400)
	m.container("2a", 100, 1<<20, 1000)
	m.container("3b", 200, 1<<20, 1000)
	m.container("4c", 5000, 7<<20, 0)
	m.container("6e", 1, 1, 0)
	if ps := read(0); ps != nil {
		t.Fatalf("points at once: %+v", ps)
	}
	for _, d := range []time.Duration{10 * time.Millisecond, 30 * time.Millisecond} {
		r.Request(metrics.Sample{Upstream: "shop-web-1:80", Status: 200, Duration: d})
	}
	r.Request(metrics.Sample{Upstream: "shop-web-2:80", Status: 502, Duration: time.Second})
	r.Request(metrics.Sample{Upstream: "shop-web-2:80", Status: 101, Duration: time.Hour, Stream: true})
	r.Request(metrics.Sample{Upstream: "stranger:80", Status: 500})
	for i := 1; i <= 5; i++ {
		f := float64(i)
		m.host(1000+i*500, 400) // half a core
		m.container("2a", 100+f, 1<<20, 1000+int64(i)*10)
		m.container("3b", 200+f, 3<<20, 1000)
		if ps := read(i * 10); ps != nil {
			t.Fatalf("points before the minute is over: %+v", ps)
		}
	}
	ps := read(60)
	web := by(ps, "s/shop-web")
	if web == nil || !web.At.Equal(at) || math.Abs(web.CPU-0.2) > 0.001 || math.Abs(web.CPUMax-0.2) > 0.001 || web.Copies != 2 ||
		web.MemMax != 4<<20 || web.MemLimit != 512<<20 || web.NetRx != 50 || web.NetTx != 100 || math.Abs(web.Throttled-1) > 0.001 || web.Restarts != 0 {
		t.Fatalf("service %+v", web)
	}
	if web.Requests != 4 || web.Errors != 1 || plan.Percentile(web.Latency, 0.95) < 800*time.Millisecond || plan.Percentile(web.Latency, 1) > 2*time.Second {
		t.Fatalf("requests %+v", web)
	}
	if h := by(ps, "host"); h == nil || math.Abs(h.CPU-0.5) > 0.001 || h.Mem != 600*1024 || h.MemLimit != 1000*1024 || h.Pressure != 12.5 {
		t.Fatalf("host %+v", h)
	}
	if d := by(ps, "c/db"); d == nil || d.CPU != 0 || d.Mem != 7<<20 || len(ps) != 3 {
		t.Fatalf("db %+v of %d subjects", d, len(ps))
	}

	// The database restarts: its counters begin again, in another cgroup.
	if err := os.RemoveAll(filepath.Join(m.root, m.dir("4c"))); err != nil {
		t.Fatal(err)
	}
	m.container("4c", 2, 7<<20, 0)
	read(70)
	// Docker not answering is no container gone and none restarted.
	failing = errors.New("docker is busy")
	read(80)
	failing = nil
	// A copy that came after the last reading counts from its start.
	list = append(list, copyOf("7f", "shop-web-3"))
	m.container("7f", 3, 1<<20, 0)
	read(90)
	ps = read(120) // 40 s of that minute were read
	if d := by(ps, "c/db"); d.Restarts != 1 || math.Abs(d.CPU*40-2) > 0.01 {
		t.Fatalf("restarted db %+v", d)
	}
	if w := by(ps, "s/shop-web"); w.Restarts != 0 || w.Copies != 3 || math.Abs(w.CPU*40-3) > 0.01 {
		t.Fatalf("with a new copy %+v", w)
	}
	// The machine slept: what it did meanwhile is not one busy minute.
	m.container("4c", 9000, 7<<20, 0)
	read(4000)
	if ps := read(4030); by(ps, "c/db") != nil && by(ps, "c/db").CPU > 1 {
		t.Fatalf("after sleeping %+v", by(ps, "c/db"))
	}
}

func TestQueueSurvivesTheServer(t *testing.T) {
	q := &Queue{Dir: filepath.Join(t.TempDir(), "metrics"), Max: 3}
	at := time.Unix(1_800_000_000, 0).Truncate(time.Minute)
	for i := range 5 {
		if err := q.Put([]plan.MetricPoint{{At: at.Add(time.Duration(i) * time.Minute), Subject: "host"}}); err != nil {
			t.Fatal(err)
		}
	}
	down := errors.New("down")
	if err := q.Deliver(t.Context(), func(context.Context, []plan.MetricPoint) error { return down }); !errors.Is(err, down) {
		t.Fatal(err)
	}
	var got []plan.MetricPoint
	take := func(_ context.Context, ps []plan.MetricPoint) error { got = append(got, ps...); return nil }
	if err := q.Deliver(t.Context(), take); err != nil || len(got) != 3 || !got[0].At.Equal(at.Add(2*time.Minute)) {
		t.Fatalf("%v: %+v, want the latest three, oldest first", err, got)
	}
	if err := q.Deliver(t.Context(), take); err != nil || len(got) != 3 {
		t.Fatalf("sent again: %d", len(got))
	}
	// What the server will never take does not hold up the rest.
	_ = q.Put([]plan.MetricPoint{{At: at, Subject: "host"}})
	if err := q.Deliver(t.Context(), func(context.Context, []plan.MetricPoint) error { return ErrRefused }); err != nil {
		t.Fatal(err)
	}
	if left, _ := q.names(); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// A restart of the agent cuts a minute in two, and a minute is stored once: the
// one that stops tells its part, the other adds its own to the next minute.
func TestARestartedAgentLosesNoRequest(t *testing.T) {
	m := machine{t, t.TempDir()}
	m.host(1000, 400)
	m.container("2a", 100, 1<<20, 0)
	web := runtime.Observed{ID: "2a", Name: "shop-web-1", Running: true, Labels: map[string]string{runtime.LabelService: "shop-web", runtime.LabelRelease: "r1"}}
	recorder := func() *Recorder {
		return &Recorder{Root: m.root, List: func(context.Context) ([]runtime.Observed, error) { return []runtime.Observed{web}, nil }}
	}
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	failed := metrics.Sample{Upstream: "shop-web-1:80", Status: 502}

	r := recorder()
	r.Read(t.Context(), at)
	r.Read(t.Context(), at.Add(10*time.Second))
	r.Request(failed)
	if w := by(r.close(true), "s/shop-web"); w == nil || !w.At.Equal(at) || w.Errors != 1 {
		t.Fatalf("the one that stops: %+v", w)
	}

	r = recorder()
	r.Read(t.Context(), at.Add(15*time.Second))
	r.Request(failed)
	r.Read(t.Context(), at.Add(50*time.Second))
	if ps := r.Read(t.Context(), at.Add(60*time.Second)); ps != nil {
		t.Fatalf("its first minute is not its own: %+v", ps)
	}
	r.Request(failed)
	r.Read(t.Context(), at.Add(100*time.Second))
	if w := by(r.Read(t.Context(), at.Add(120*time.Second)), "s/shop-web"); w == nil || !w.At.Equal(at.Add(time.Minute)) || w.Requests != 2 || w.Errors != 2 || w.Copies != 1 {
		t.Fatalf("the one that starts: %+v", w)
	}
}

// one is a recorder over a database that has run for ten hours, read every ten
// seconds from a whole minute on.
type one struct {
	machine
	*Recorder
	db   runtime.Observed
	err  error
	now  time.Time
	sums plan.MetricPoint
}

func newOne(t *testing.T) *one {
	o := &one{machine: machine{t, t.TempDir()}, db: runtime.Observed{ID: "4c", Name: "db", Running: true, State: "running"},
		now: time.Date(2026, 12, 28, 9, 59, 50, 0, time.UTC)}
	o.Recorder = &Recorder{Root: o.root, List: func(context.Context) ([]runtime.Observed, error) {
		if o.err != nil {
			return nil, o.err
		}
		return []runtime.Observed{o.db}, nil
	}}
	o.machine.host(1000, 400)
	o.container("4c", 36000, 7<<20, 5<<30)
	return o
}

// read reads n times and adds up what the minutes say.
func (o *one) read(n int) {
	for range n {
		o.now = o.now.Add(10 * time.Second)
		if p := by(o.Read(o.t.Context(), o.now), "c/db"); p != nil {
			o.sums.CPUMax = max(o.sums.CPUMax, p.CPUMax)
			o.sums.CPU += p.CPU
			o.sums.NetRx += p.NetRx
			o.sums.Restarts += p.Restarts
			o.sums.OOM += p.OOM
		}
	}
}

func (o *one) state(s string) { o.db.State, o.db.Running = s, s == "running" }

func (o *one) again() {
	dir := filepath.Join(o.root, o.dir("4c"))
	// The old one stays until the new one is there: a disk may give a new
	// directory the number of one just removed, which the kernel's cgroups never do.
	if err := os.Rename(dir, dir+".old"); err != nil {
		o.t.Fatal(err)
	}
	o.container("4c", 1, 7<<20, 0)
	if err := os.RemoveAll(dir + ".old"); err != nil {
		o.t.Fatal(err)
	}
}

func TestAPausedContainerIsNoNewOne(t *testing.T) {
	o := newOne(t)
	o.read(3)
	o.state("paused")
	o.read(3)
	o.state("running")
	o.read(12)
	if o.sums.CPUMax != 0 || o.sums.NetRx != 0 || o.sums.Restarts != 0 {
		t.Fatalf("%+v", o.sums)
	}
}

func TestAnAgentThatStartsWithoutDockerCountsFromThen(t *testing.T) {
	o := newOne(t)
	o.err = errors.New("docker is starting")
	o.read(3)
	o.err = nil
	o.read(12)
	if o.sums.CPUMax != 0 || o.sums.NetRx != 0 {
		t.Fatalf("%+v", o.sums)
	}
}

// What it used while Docker did not answer is not used within ten seconds.
func TestReadingsThatFailMakeNoPeak(t *testing.T) {
	o := newOne(t)
	o.read(5)
	o.err = errors.New("docker is busy")
	o.read(5) // into the next minute
	o.err = nil
	o.container("4c", 36060, 7<<20, 5<<30) // one core for a minute
	o.read(12)
	if math.Abs(o.sums.CPUMax-1) > 0.01 || o.sums.CPU > 1 {
		t.Fatalf("%+v", o.sums)
	}
}

// Docker waits longer and longer before it starts a crashing container again, and
// the kernel's count of a kill goes with the container.
func TestACrashLoopIsCounted(t *testing.T) {
	o := newOne(t)
	o.read(3)
	for range 2 {
		o.Killed("4c")
		o.state("restarting")
		o.read(2)
		o.state("running")
		o.again()
		o.read(3)
	}
	// A child process was killed: Docker tells it and the kernel counts it.
	o.write(o.dir("4c")+"/memory.events", "oom 1\noom_kill 1\n")
	o.Killed("4c")
	o.read(10)
	if o.sums.Restarts != 2 || o.sums.OOM != 3 || o.sums.CPUMax > 0.2 {
		t.Fatalf("%+v", o.sums)
	}
}
