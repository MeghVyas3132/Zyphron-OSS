package observe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

const gb = 1 << 30

type rig struct {
	*Monitor
	t     *testing.T
	rt    *runtime.Fake
	now   time.Time
	avail uint64
}

func newRig(t *testing.T, dir string) *rig {
	r := &rig{t: t, rt: runtime.NewFake(), now: time.Unix(1_800_000_000, 0), avail: 3 * gb}
	r.Monitor = &Monitor{Dir: dir, RT: r.rt, Log: slog.New(slog.DiscardHandler), Now: func() time.Time { return r.now },
		Password: func(context.Context) (string, error) { return "pw", nil },
		Memory:   func() (uint64, uint64, error) { return 4 * gb, r.avail, nil }}
	return r
}

// until calls Sync until what it says satisfies ok.
func (r *rig) until(want *plan.Monitoring, ok func(run []plan.Container, keep []string) bool) (kinds []string) {
	r.t.Helper()
	for range 200 {
		run, keep, evs := r.Sync(r.t.Context(), want, false)
		for _, e := range evs {
			kinds = append(kinds, e.Kind)
		}
		if ok(run, keep) {
			return kinds
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("never: %+v", r.Status())
	return nil
}

func all(run []plan.Container, keep []string) bool { return len(run) == 5 && keep == nil }

func TestAppsComeFirst(t *testing.T) {
	r := newRig(t, t.TempDir())
	want := &plan.Monitoring{Host: "grafana.zyphron.example", Network: "zyphron", KeepDays: 7}
	sync := func(disk bool) (int, []string) {
		run, _, evs := r.Sync(t.Context(), want, disk)
		var kinds []string
		for _, e := range evs {
			kinds = append(kinds, e.Kind)
		}
		return len(run), kinds
	}

	r.avail = 1 * gb // 4 GB * 12 % + 700 MB do not fit
	if n, _ := sync(false); n != 0 || r.Status().State != "paused" {
		t.Fatal(n, r.Status())
	}
	r.avail = 3 * gb
	if n, _ := sync(true); n != 0 || !strings.Contains(r.Status().Why, "disk") {
		t.Fatal("blames something else than the disk", n, r.Status())
	}
	if kinds := r.until(want, all); !slices.Equal(kinds, []string{KindOn}) || r.Status().State != "on" || !r.Running() {
		t.Fatal(kinds, r.Status())
	}
	if b, err := os.ReadFile(filepath.Join(r.Dir, "grafana-password")); err != nil || string(b) != "pw" {
		t.Fatal(string(b), err)
	}

	r.avail = gb / 4
	if n, _ := sync(false); n != 5 {
		t.Fatal("stopped at once")
	}
	r.now = r.now.Add(lowFor)
	if n, kinds := sync(false); n != 0 || !slices.Equal(kinds, []string{KindPaused}) || r.Running() {
		t.Fatal(n, kinds)
	}
	r.avail = 3 * gb
	_, _ = sync(false)
	r.now = r.now.Add(roomFor / 2)
	if n, _ := sync(false); n != 0 {
		t.Fatal("back too soon")
	}
	r.now = r.now.Add(roomFor / 2)
	if n, kinds := sync(false); n != 5 || !slices.Equal(kinds, []string{KindOn}) {
		t.Fatal(n, kinds)
	}
	if n, kinds := sync(true); n != 0 || !slices.Equal(kinds, []string{KindPaused}) {
		t.Fatal("a filling disk did not pause it", n, kinds)
	}
	if run, keep, _ := r.Sync(t.Context(), nil, false); run != nil || keep != nil || r.Status() != nil {
		t.Fatal("not off")
	}
}

// A new agent, perhaps with other versions, must not take down what runs while
// it prepares, nor when that fails.
func TestARestartedAgentKeepsWhatRuns(t *testing.T) {
	dir := t.TempDir()
	want := &plan.Monitoring{Host: "grafana.zyphron.example"}
	first := newRig(t, dir)
	first.until(want, all)

	second := newRig(t, dir)
	image := Images()[0].Image
	second.rt.FailPull(image)
	second.until(want, func(_ []plan.Container, keep []string) bool {
		if len(keep) != 5 {
			t.Fatal("not kept")
		}
		return strings.Contains(second.Status().Why, "could not be prepared")
	})
	second.rt.AddImage(image)
	second.now = second.now.Add(retryAfter)
	if kinds := second.until(want, all); len(kinds) != 0 {
		t.Fatal("said it was turned on again", kinds)
	}
}

func TestOnlyWhatMustIsReachable(t *testing.T) {
	for _, c := range parts(plan.Monitoring{Network: "zyphron"}, "/c", "/s") {
		if slices.Contains(c.Networks, "zyphron") != (c.Service == Grafana) {
			t.Errorf("%s is on %v", c.Service, c.Networks)
		}
		for _, p := range c.Ports {
			if p.HostIP != "127.0.0.1" {
				t.Errorf("%s publishes %+v", c.Service, p)
			}
		}
		if c.MemoryMB == 0 || c.OOMScoreAdj == 0 || !strings.Contains(c.Image, ":") {
			t.Errorf("%s has no limit, or no version", c.Service)
		}
	}
}

func TestRender(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_000)
	lat := make([]int, 10)
	lat[9] = 4
	got := string(render([]plan.MetricPoint{{At: at, Subject: "host", CPU: 1.5, DiskUsed: 7, Pressure: 50},
		{At: at, Subject: plan.ServiceSubject("shop-web"), Requests: 4, Errors: 1, Latency: lat}, {At: at, Subject: plan.ContainerSubject("db")}}))
	for _, want := range []string{`zyphron_cpu_cores{kind="host",name="host"} 1.5 1800000000000`, `zyphron_cpu_pressure_ratio{kind="host",name="host"} 0.5`,
		`zyphron_request_errors{kind="service",name="shop-web"} 1`, `zyphron_latency_seconds{kind="service",name="shop-web",quantile="p95"}`, `zyphron_copies{kind="container",name="db"} 0`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
}

type follower struct {
	mu    sync.Mutex
	since []time.Time
	base  time.Time
}

func (f *follower) Follow(ctx context.Context, id string, since time.Time, line func(time.Time, bool, []byte)) error {
	f.mu.Lock()
	f.since = append(f.since, since)
	f.mu.Unlock()
	if id == "own" {
		return errors.New("followed its own")
	}
	for i := range 3 {
		if at := f.base.Add(time.Duration(i) * time.Second); !at.Before(since) {
			line(at, i == 1, []byte{'l', byte('0' + i)})
		}
	}
	<-ctx.Done()
	return nil
}

func TestShipperLosesAndRepeatsNothing(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]string
	away := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if away {
			away = false
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		dec := json.NewDecoder(r.Body)
		for {
			var m map[string]string
			if err := dec.Decode(&m); errors.Is(err, io.EOF) {
				return
			} else if err != nil {
				t.Error(err)
				return
			}
			got = append(got, m)
		}
	}))
	defer srv.Close()
	f := &follower{base: time.Now().Add(-time.Minute).Truncate(time.Second)}
	path := filepath.Join(t.TempDir(), "sent.json")
	run := func(until func() bool) {
		ctx, cancel := context.WithCancel(t.Context())
		s := &Shipper{RT: f, URL: srv.URL, Path: path, Log: slog.New(slog.DiscardHandler), Tick: 10 * time.Millisecond, On: func() bool { return true },
			List: func(context.Context) ([]runtime.Observed, error) {
				return []runtime.Observed{{ID: "a", Name: "shop-web-r1-1", Running: true, Labels: map[string]string{runtime.LabelService: "shop-web"}},
					{ID: "own", Name: "x", Running: true, Labels: map[string]string{runtime.LabelService: Logs}}, {ID: "off", State: "created"}}, nil
			}}
		done := make(chan struct{})
		go func() { s.Run(ctx); close(done) }()
		for deadline := time.Now().Add(15 * time.Second); !until(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Error("never")
				break
			}
		}
		cancel()
		<-done
	}
	run(func() bool {
		mu.Lock()
		defer mu.Unlock()
		b, _ := os.ReadFile(path)
		return len(got) == 3 && len(b) > 2
	})
	if got[1]["stream"] != "stderr" || got[0]["service"] != "shop-web" || got[2]["_msg"] != "l2" {
		t.Fatal(got)
	}
	run(func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.since) == 2 })
	time.Sleep(1200 * time.Millisecond)
	if len(got) != 3 || !f.since[1].Equal(f.base.Add(2*time.Second)) {
		t.Fatal("sent again", got, f.since)
	}
}

// crasher ends at once each time it is started; every reading finds what the
// runs until then wrote.
type crasher struct {
	mu    sync.Mutex
	base  time.Time
	runs  int
	reads map[string]int
}

func (c *crasher) Follow(ctx context.Context, id string, since time.Time, line func(time.Time, bool, []byte)) error {
	if ctx.Err() != nil {
		return nil
	}
	c.mu.Lock()
	c.reads[id]++
	if id == "loop" {
		c.runs++
	}
	n := c.runs
	c.mu.Unlock()
	if id == "loop" {
		for i := range n {
			if at := c.base.Add(time.Duration(i) * time.Second); !at.Before(since) {
				line(at, true, fmt.Appendf(nil, "panic %d", i))
			}
		}
	}
	return nil
}

// What a container says before it crashes is what its owner looks for, and at
// each look it may have ended already.
func TestShipperReadsWhatCrashes(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		dec := json.NewDecoder(r.Body)
		for m := map[string]string{}; dec.Decode(&m) == nil; {
			got = append(got, m["_msg"])
		}
	}))
	defer srv.Close()
	c := &crasher{base: time.Now().Add(-time.Minute), reads: map[string]int{}}
	ctx, cancel := context.WithCancel(t.Context())
	s := &Shipper{RT: c, URL: srv.URL, Path: filepath.Join(t.TempDir(), "sent.json"), Log: slog.New(slog.DiscardHandler), Tick: 20 * time.Millisecond,
		On: func() bool { return true }, List: func(context.Context) ([]runtime.Observed, error) {
			return []runtime.Observed{{ID: "loop", Name: "shop-web-r1-1", State: "restarting"}, {ID: "old", Name: "shop-web-r0-1", State: "exited"}}, nil
		}}
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	time.Sleep(1500 * time.Millisecond)
	cancel()
	<-done
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(got) < 5 || c.reads["old"] != 1 {
		t.Fatalf("got %q, read the stopped one %d times", got, c.reads["old"])
	}
	for i, m := range got {
		if m != fmt.Sprintf("panic %d", i) {
			t.Fatalf("lost or repeated: %q", got)
		}
	}
}

// A restore streams a whole database through a job's output: that is no log.
func TestJobsOfZyphronAreNotShipped(t *testing.T) {
	for want, labels := range map[bool][]map[string]string{
		true:  {{runtime.LabelJob: "true"}},
		false: {{runtime.LabelJob: "true", runtime.LabelCron: "a/b"}, {runtime.LabelJob: "true", runtime.LabelCommand: "a/r1"}, {runtime.LabelService: "shop-web"}, nil},
	} {
		for _, l := range labels {
			if private(runtime.Observed{Labels: l}) != want {
				t.Errorf("%v: want private %v", l, want)
			}
		}
	}
}
