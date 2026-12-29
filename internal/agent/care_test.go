package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// ward is a caretaker over fake services, with a clock the test moves.
type ward struct {
	t        *testing.T
	rt       *runtime.Fake
	c        *Caretaker
	now      time.Time
	services []plan.Service
	system   []plan.Container
	codes    map[string]int // container name -> status it answers (default 200)
	probeErr error
	stats    metrics.Stats
	ctx      context.Context
}

func (w *ward) Probe(_ context.Context, upstream, _ string) (int, error) {
	if w.probeErr != nil {
		return 0, w.probeErr
	}
	name, _, _ := strings.Cut(upstream, ":")
	if c, ok := w.codes[name]; ok {
		return c, nil
	}
	return 200, nil
}

func (w *ward) Stats([]string, time.Time) metrics.Stats { return w.stats }

func newWard(t *testing.T, services ...plan.Service) *ward {
	w := &ward{t: t, rt: runtime.NewFake(), now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), services: services, codes: map[string]int{}, ctx: t.Context()}
	w.c = &Caretaker{RT: w.rt, Probe: w, Stats: w, StatePath: filepath.Join(t.TempDir(), "care.json"), Now: func() time.Time { return w.now }}
	for _, s := range services {
		for i := 1; i <= s.ReplicaCount(); i++ {
			w.add(s, i)
		}
	}
	return w
}

func (w *ward) add(s plan.Service, i int) string {
	return w.rt.Add(runtime.Observed{Name: fmt.Sprintf("%s-%s-%d", s.ID(), s.Stable.ReleaseID, i), Image: s.ID(), Running: true,
		Labels: map[string]string{LabelManaged: "true", LabelService: s.ID(), LabelRelease: s.Stable.ReleaseID}})
}

// pass ticks every 15 s for d and returns the kinds seen.
func (w *ward) pass(d time.Duration) []string {
	var out []string
	for end := w.now.Add(d); w.now.Before(end); {
		w.now = w.now.Add(15 * time.Second)
		for _, e := range w.c.Tick(w.ctx, w.services, w.system) {
			out = append(out, strings.TrimPrefix(e.Kind, "incident.")+" "+e.Service)
		}
	}
	return out
}

func (w *ward) want(got []string, want ...string) {
	w.t.Helper()
	if !slices.Equal(got, want) {
		w.t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func (w *ward) restarts() int {
	n := 0
	for _, c := range w.rt.Calls {
		if strings.HasPrefix(c, "restart ") {
			n++
		}
	}
	return n
}

func svc(name string, replicas int) plan.Service {
	return plan.Service{Project: "shop", Name: name, Port: 80, Replicas: replicas, Stable: &plan.Version{ReleaseID: "r1"}}
}

func TestCareRestartsAHungCopy(t *testing.T) {
	w := newWard(t, svc("web", 1), svc("api", 1))
	w.want(w.pass(5 * time.Minute))
	w.codes["shop-web-r1-1"] = 502
	w.want(w.pass(45 * time.Second)) // a blip is not an incident
	w.rt.OnRestart(func(string) { delete(w.codes, "shop-web-r1-1") })
	w.want(w.pass(5*time.Minute), "service_down shop-web", "care.restarted shop-web", "service_down.resolved shop-web")
	if w.restarts() != 1 {
		t.Fatalf("calls %v", w.rt.Calls)
	}
}

func TestCareGivesUpAndTriesHourly(t *testing.T) {
	w := newWard(t, svc("web", 1), svc("api", 1))
	w.pass(time.Minute)
	w.codes["shop-web-r1-1"] = 500
	w.want(w.pass(30*time.Minute), "service_down shop-web", "care.restarted shop-web", "care.restarted shop-web", "care.restarted shop-web", "care.gave_up shop-web")
	if got := w.pass(3 * time.Hour); len(got) < 2 || len(got) > 3 {
		t.Fatalf("hourly tries: %v", got)
	}
	delete(w.codes, "shop-web-r1-1")
	w.want(w.pass(5*time.Minute), "service_down.resolved shop-web")
}

// A copy that hangs again soon after each restart is not restarted for ever.
func TestCareCountsRestartsOfACopyThatKeepsHanging(t *testing.T) {
	w := newWard(t, svc("web", 1), svc("api", 1))
	w.rt.OnRestart(func(string) { delete(w.codes, "shop-web-r1-1") })
	var got []string
	for range 5 {
		got = append(got, w.pass(3*time.Minute)...)
		w.codes["shop-web-r1-1"] = 500
		got = append(got, w.pass(2*time.Minute)...)
	}
	if w.restarts() != 3 || !slices.Contains(got, "care.gave_up shop-web") {
		t.Fatalf("%d restarts, %v", w.restarts(), got)
	}
}

func TestCareRestartsOneCopyAtATime(t *testing.T) {
	w := newWard(t, svc("web", 3), svc("api", 1))
	w.pass(time.Minute)
	w.codes["shop-web-r1-1"], w.codes["shop-web-r1-2"] = 500, 500
	got := w.pass(75 * time.Second)
	w.want(got, "care.restarted shop-web")
}

func TestCareLeavesReleasesAndNoHealAlone(t *testing.T) {
	busy := svc("web", 1)
	busy.Candidate = &plan.Version{ReleaseID: "r2"}
	off := svc("api", 1)
	off.NoHeal = true
	w := newWard(t, busy, off, svc("ok", 1))
	w.codes["shop-web-r1-1"], w.codes["shop-api-r1-1"] = 500, 500
	w.want(w.pass(20*time.Minute), "service_down shop-api")
	if w.restarts() != 0 {
		t.Fatalf("calls %v", w.rt.Calls)
	}
}

// Every app failing at once is not the apps' fault.
func TestCareEdgeDownRestartsNothing(t *testing.T) {
	w := newWard(t, svc("web", 1), svc("api", 1))
	w.pass(time.Minute)
	w.codes["shop-web-r1-1"], w.codes["shop-api-r1-1"] = 502, 502
	w.want(w.pass(20*time.Minute), "edge_down host")
	clear(w.codes)
	w.want(w.pass(time.Minute), "edge_down.resolved host")
	if w.restarts() != 0 {
		t.Fatalf("calls %v", w.rt.Calls)
	}
}

func TestCareDoesNotJudgeThroughABrokenProbe(t *testing.T) {
	w := newWard(t, svc("web", 1))
	w.pass(time.Minute)
	w.probeErr = errors.New("dial unix probe.sock: no such file")
	w.want(w.pass(20 * time.Minute))
}

func TestCareDockerDown(t *testing.T) {
	w := newWard(t, svc("web", 1))
	w.rt.FailList(errors.New("cannot connect"))
	w.want(w.pass(5*time.Minute), "docker_down host")
	w.rt.FailList(nil)
	w.want(w.pass(time.Minute), "docker_down.resolved host")
}

func TestCareRemembersAcrossRestarts(t *testing.T) {
	w := newWard(t, svc("web", 1), svc("api", 1))
	w.services[0].NoHeal = true
	w.pass(time.Minute)
	w.codes["shop-web-r1-1"] = 500
	w.want(w.pass(5*time.Minute), "service_down shop-web")
	old := w.c
	w.c = &Caretaker{RT: w.rt, Probe: w, Stats: w, StatePath: old.StatePath, Now: old.Now}
	w.want(w.pass(5 * time.Minute)) // not reported twice
	clear(w.codes)
	w.want(w.pass(2*time.Minute), "service_down.resolved shop-web")
}

func TestCareClosesWhatWasRemoved(t *testing.T) {
	w := newWard(t, svc("web", 1), svc("api", 1))
	w.services[0].NoHeal = true
	w.codes["shop-web-r1-1"] = 500
	w.want(w.pass(5*time.Minute), "service_down shop-web")
	w.services = w.services[1:]
	w.want(w.pass(time.Minute), "service_down.resolved shop-web")
}

func TestCareErrorRate(t *testing.T) {
	w := newWard(t, svc("web", 1))
	w.stats = metrics.Stats{Requests: 40, ErrorRate: 0.5}
	w.want(w.pass(15 * time.Minute)) // too few to judge
	w.stats = metrics.Stats{Requests: 400, ErrorRate: 0.06}
	w.want(w.pass(5*time.Minute), "errors_high shop-web")
	w.stats.ErrorRate = 0.03
	w.want(w.pass(5 * time.Minute)) // between: stays open
	w.stats.ErrorRate = 0.01
	w.want(w.pass(time.Minute), "errors_high.resolved shop-web")
}

func TestCareComponents(t *testing.T) {
	w := newWard(t, svc("web", 1))
	w.system = []plan.Container{{Service: "zyphron-postgres", Name: "zyphron-postgres"}}
	id := w.rt.Add(runtime.Observed{Name: "zyphron-postgres", Image: "pg", Running: true, Labels: map[string]string{LabelManaged: "true", LabelService: "zyphron-postgres"}})
	w.want(w.pass(5 * time.Minute))
	w.rt.Unhealthy("pg")
	w.want(w.pass(5*time.Minute), "component_down zyphron-postgres")
	w.rt.Recover("pg")
	w.want(w.pass(time.Minute), "component_down.resolved zyphron-postgres")
	if w.restarts() != 0 {
		t.Fatalf("restarted %s", id)
	}
}

func TestCareStopsQuietly(t *testing.T) {
	w := newWard(t, svc("web", 1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w.ctx, w.probeErr = ctx, context.Canceled
	w.want(w.pass(5 * time.Minute))
}

func TestCleanerRemovesOnlyWhatItPulledAndNobodyNeeds(t *testing.T) {
	rt := runtime.NewFake()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "images.json")
	c := &Cleaner{RT: rt, StatePath: path, Now: func() time.Time { return now }}
	for _, i := range []string{"live", "old", "running", "handmade", "cron"} {
		rt.AddImage(i)
		if i != "handmade" {
			c.Pulled(i)
		}
	}
	rt.Add(runtime.Observed{Name: "x", Image: "running", Running: true})
	p := plan.Plan{Services: []plan.Service{{Project: "a", Name: "b", Stable: &plan.Version{ReleaseID: "r", Container: plan.Container{Image: "live"}}}},
		Containers: []plan.Container{{Service: "cron", Image: "cron"}}}
	has := func(i string) bool { ok, _ := rt.HasImage(t.Context(), i); return ok }
	now = now.Add(25 * time.Hour)
	if evs := c.Tick(t.Context(), p, nil, false); len(evs) != 0 || !has("old") {
		t.Fatalf("too early: %v", evs)
	}
	// A restart of the agent keeps the list; a filling disk shortens the wait.
	c = &Cleaner{RT: rt, StatePath: path, Now: c.Now}
	evs := c.Tick(t.Context(), p, nil, true)
	if len(evs) != 1 || evs[0].Kind != KindCareCleaned || has("old") {
		t.Fatalf("events %+v", evs)
	}
	for _, i := range []string{"live", "running", "handmade", "cron"} {
		if !has(i) {
			t.Errorf("%s was removed", i)
		}
	}
	rt.FailList(errors.New("away"))
	now = now.Add(30 * 24 * time.Hour)
	if evs := c.Tick(t.Context(), plan.Plan{}, nil, true); len(evs) != 0 || !has("live") {
		t.Fatalf("cleaned without knowing what runs: %v", evs)
	}
}

var _ release.Prober = (*ward)(nil)

type imageHost struct {
	*runtime.Fake
	images  []runtime.LocalImage
	removed []string
	slow    chan struct{}
}

func (h *imageHost) Images(context.Context) ([]runtime.LocalImage, error) { return h.images, nil }
func (h *imageHost) RemoveImage(_ context.Context, ref string) (int64, error) {
	if h.slow != nil {
		<-h.slow
	}
	h.removed = append(h.removed, ref)
	h.images = slices.DeleteFunc(slices.Clone(h.images), func(i runtime.LocalImage) bool { return slices.Contains(i.Names, ref) || i.ID == ref })
	return 1, nil
}

func TestTheOwnerCleansTheDisk(t *testing.T) {
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	h := &imageHost{Fake: runtime.NewFake(), images: []runtime.LocalImage{
		{ID: "sha256:1", Names: []string{"app@sha256:x"}, Size: 1 << 30, Created: old, Used: true},
		{ID: "sha256:2", Names: []string{"app@sha256:rollback"}, Size: 1, Created: old},
		{ID: "sha256:3", Size: 1, Created: old}, // imported by id; a release keeps it
		{ID: "sha256:4", Names: []string{"app@sha256:old"}, Size: 5, Created: old},
		{ID: "sha256:5", Size: 7, Created: old}, // without a name: it may be the owner's only copy
		{ID: "sha256:6", Names: []string{"handmade:1"}, Size: 11, Created: old},
		{ID: "sha256:7", Names: []string{"new:1"}, Size: 1, Created: now},
		{ID: "sha256:8", Names: []string{"justpulled:1"}, Size: 1, Created: old},
	}}
	c := &Cleaner{RT: h, StatePath: filepath.Join(t.TempDir(), "images.json"), Now: func() time.Time { return now.Add(-2 * time.Hour) }}
	c.Pulled("app@sha256:old")
	c.Now = func() time.Time { return now }
	c.Pulled("justpulled:1")
	keep := []string{"app@sha256:rollback", "sha256:3"}
	st, err := c.Disk(t.Context(), plan.DiskAsk{Keep: keep}, time.Second)
	if err != nil || st.Images != 8 || st.Unused != 1 || st.UnusedBytes != 5 || st.Others != 2 || st.OthersBytes != 18 || len(h.removed) != 0 {
		t.Fatalf("%+v %v %v", st, err, h.removed)
	}
	st, err = c.Disk(t.Context(), plan.DiskAsk{Keep: keep, Clean: true}, time.Second)
	if err != nil || st.Images != 7 || st.Unused != 0 || st.Others != 2 || strings.Join(h.removed, " ") != "app@sha256:old" {
		t.Fatalf("%+v %v %v", st, err, h.removed)
	}
	if evs := c.Tick(t.Context(), plan.Plan{}, nil, false); len(evs) != 1 || !strings.Contains(evs[0].Message, "1 of 1") {
		t.Fatalf("%+v", evs)
	}
	// A slow disk: the answer does not wait, and the agent's loop is not held up.
	h.slow = make(chan struct{})
	if st, err = c.Disk(t.Context(), plan.DiskAsk{Keep: keep, Clean: true, All: true}, time.Millisecond); err != nil || !st.Cleaning {
		t.Fatalf("%+v %v", st, err)
	}
	c.Pulled("other")
	if evs := c.Tick(t.Context(), plan.Plan{}, nil, false); len(evs) != 0 {
		t.Fatalf("%+v", evs)
	}
	close(h.slow)
	for i := 0; ; i++ {
		if evs := c.Tick(t.Context(), plan.Plan{}, nil, false); len(evs) == 1 {
			break
		} else if i > 1000 {
			t.Fatal("never done")
		}
		time.Sleep(time.Millisecond)
	}
	if h.removed[len(h.removed)-1] != "handmade:1" || len(h.images) != 5 {
		t.Fatalf("%v, %d left", h.removed, len(h.images))
	}
}

// One broken copy of two is no outage: visitors are served.
func TestCareOneBrokenCopyIsNoOutage(t *testing.T) {
	w := newWard(t, svc("web", 2), svc("api", 1))
	w.pass(time.Minute)
	w.codes["shop-web-r1-2"] = 500
	w.want(w.pass(30*time.Minute), "care.restarted shop-web", "care.restarted shop-web", "care.restarted shop-web", "copy_down shop-web", "care.gave_up shop-web")
	w.codes["shop-web-r1-1"] = 500 // now nobody is
	if got := w.pass(3 * time.Minute); got[0] != "service_down shop-web" {
		t.Fatal(got)
	}
	delete(w.codes, "shop-web-r1-1")
	if got := w.pass(5 * time.Minute); !slices.Contains(got, "service_down.resolved shop-web") || slices.Contains(got, "copy_down.resolved shop-web") {
		t.Fatal(got)
	}
	delete(w.codes, "shop-web-r1-2")
	w.want(w.pass(5*time.Minute), "copy_down.resolved shop-web")
}

// Copies that hang together all get their restarts, not the first three only.
func TestCareRestartsEveryHungCopy(t *testing.T) {
	w := newWard(t, svc("web", 6), svc("api", 1))
	w.pass(time.Minute)
	for i := 1; i <= 6; i++ {
		w.codes[fmt.Sprintf("shop-web-r1-%d", i)] = 500
	}
	w.rt.OnRestart(func(string) { delete(w.codes, strings.TrimPrefix(w.rt.Calls[len(w.rt.Calls)-1], "restart ")) })
	got := w.pass(10 * time.Minute)
	if w.restarts() != 6 || slices.Contains(got, "care.gave_up shop-web") || !slices.Contains(got, "service_down.resolved shop-web") {
		t.Fatalf("%d restarts, %v", w.restarts(), got)
	}
}

// Nobody asks any more: that is no proof that the errors are gone.
func TestCareErrorsStayOpenWithoutVisitors(t *testing.T) {
	w := newWard(t, svc("web", 1))
	w.stats = metrics.Stats{Requests: 400, ErrorRate: 1}
	w.want(w.pass(15*time.Minute), "errors_high shop-web")
	w.stats = metrics.Stats{}
	w.want(w.pass(15 * time.Minute))
	w.stats = metrics.Stats{Requests: 3}
	w.want(w.pass(time.Minute), "errors_high.resolved shop-web")
}
