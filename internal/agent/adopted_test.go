package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func legacyDB(rt *runtime.Fake) string {
	return rt.AddInspected(runtime.Inspected{Name: "legacy-db-1", Image: "postgres:16", ImageID: "sha256:pg16", Running: true,
		Env: []string{"POSTGRES_DB=app"}, Mounts: []string{"pgdata:/var/lib/postgresql/data"}, Networks: []string{"legacy_default"},
		Labels: map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": "db"}})
}

func adoptedDB(id string, spec *plan.AdoptedSpec) plan.Adopted {
	return plan.Adopted{Name: "legacy-db-1", Project: "shop", ID: id, ComposeProject: "legacy", ComposeService: "db",
		Networks: []string{"zyphron-shop"}, MemoryMB: 512, Restart: "unless-stopped", Spec: spec}
}

// Live changes only: networks and limits; never create, start, stop or remove.
func TestAdoptedGetsLiveChangesOnly(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	s := &adoptState{}
	evs, seen := s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, nil)})
	if len(evs) != 0 {
		t.Fatalf("events %+v", evs)
	}
	for _, c := range rt.Calls {
		if !strings.HasPrefix(c, "connect ") && !strings.HasPrefix(c, "update ") && !strings.HasPrefix(c, "network ") {
			t.Fatalf("touched the container: %v", rt.Calls)
		}
	}
	in, _ := rt.Inspect(context.Background(), id)
	if in.MemoryMB != 512 || in.Restart != "unless-stopped" || !strings.Contains(strings.Join(in.Networks, ","), "zyphron-shop") {
		t.Fatalf("not applied: %+v", in)
	}
	// What it runs is reported, so the server can record it.
	if o := seen["legacy-db-1"]; o.ID != id || o.Spec.ImageID != "sha256:pg16" || len(o.Spec.Mounts) != 1 ||
		o.Spec.Image != "postgres:16" || len(o.Spec.Networks) != 1 || o.Spec.Networks[0] != "legacy_default" {
		t.Fatalf("observed %+v", seen)
	}
	// Nothing left to change: a second pass changes nothing.
	n := len(rt.Calls)
	s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, nil)})
	if len(rt.Calls) != n {
		t.Fatalf("second pass: %v", rt.Calls[n:])
	}
}

// A container recreated outside Zyphron (new id, new image) is found again by
// its Compose labels and reported as drift, once; a missing one, once.
func TestAdoptedDriftAndMissing(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	spec := &plan.AdoptedSpec{ImageID: "sha256:pg16", Env: []string{"POSTGRES_DB=app"}, Mounts: []string{"pgdata:/var/lib/postgresql/data"}}
	s := &adoptState{}
	if evs, _ := s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, spec)}); len(evs) != 0 {
		t.Fatalf("no drift yet: %+v", evs)
	}
	rt.Kill(id)
	evs, _ := s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, spec)})
	if len(evs) != 1 || evs[0].Kind != KindAdoptedMissing {
		t.Fatalf("missing: %+v", evs)
	}
	if evs, _ := s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, spec)}); len(evs) != 0 {
		t.Fatalf("missing reported twice: %+v", evs)
	}
	// docker compose up recreated it with another image.
	rt.AddInspected(runtime.Inspected{Name: "legacy-db-1", Image: "postgres:17", ImageID: "sha256:pg17", Running: true,
		Env: []string{"POSTGRES_DB=app"}, Mounts: []string{"pgdata:/var/lib/postgresql/data"},
		Labels: map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": "db"}})
	evs, _ = s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, spec)})
	kinds := map[string]string{}
	for _, e := range evs {
		kinds[e.Kind] = e.Message
	}
	if _, ok := kinds[KindAdoptedMissing+".resolved"]; !ok || !strings.Contains(kinds[KindAdoptedDrift], "sha256:pg17") ||
		!strings.Contains(kinds[KindAdoptedDrift], "recreated") {
		t.Fatalf("after recreation: %+v", evs)
	}
	if evs, _ := s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, spec)}); len(evs) != 0 {
		t.Fatalf("drift reported twice: %+v", evs)
	}
}

// The agent applies a plan's adopted containers and reports what they run.
func TestAgentReportsAdopted(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	p := validPlan(6)
	p.Adopted = []plan.Adopted{adoptedDB(id, nil)}
	var mu sync.Mutex
	var last plan.Status
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/plan":
			_ = json.NewEncoder(w).Encode(p)
		case "/v1/agent/status":
			var st plan.Status
			_ = json.NewDecoder(r.Body).Decode(&st)
			mu.Lock()
			last = st
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	runAgent(t, cfg(t, srv.URL, rt, &recordingProxy{}))
	waitUntil(t, "the adopted container in a status report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return last.Adopted["legacy-db-1"].Spec.ImageID == "sha256:pg16"
	})
	if in, _ := rt.Inspect(context.Background(), id); in.MemoryMB != 512 || !in.Running {
		t.Fatalf("adopted container %+v", in)
	}
}

// Limits not given keep the container's own: nothing is updated.
func TestAdoptedUnsetLimitsKept(t *testing.T) {
	rt := runtime.NewFake()
	id := rt.AddInspected(runtime.Inspected{Name: "store", Image: "minio", Running: true, MemoryMB: 256, CPUs: 1, Restart: "always"})
	s := &adoptState{}
	s.pass(context.Background(), rt, rt, []plan.Adopted{{Name: "store", Project: "shop", ID: id}})
	for _, c := range rt.Calls {
		if strings.HasPrefix(c, "update ") {
			t.Fatalf("updated a container with no limits asked: %v", rt.Calls)
		}
	}
	if in, _ := rt.Inspect(context.Background(), id); in.MemoryMB != 256 || in.CPUs != 1 || in.Restart != "always" {
		t.Fatalf("container's own settings changed: %+v", in)
	}
}

// A stopped or unhealthy adopted container is reported once, and again when
// it recovers; Zyphron does not start it.
func TestAdoptedDownReported(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	s := &adoptState{}
	a := []plan.Adopted{adoptedDB(id, nil)}
	s.pass(context.Background(), rt, rt, a)
	rt.SetDetail(id, func(in *runtime.Inspected) { in.Health = "unhealthy" })
	evs, _ := s.pass(context.Background(), rt, rt, a)
	if len(evs) != 1 || evs[0].Kind != KindAdoptedDown || !strings.Contains(evs[0].Message, "unhealthy") {
		t.Fatalf("unhealthy: %+v", evs)
	}
	rt.SetDetail(id, func(in *runtime.Inspected) { in.Health, in.Running = "", false })
	if evs, _ := s.pass(context.Background(), rt, rt, a); len(evs) != 0 {
		t.Fatalf("still down, reported again: %+v", evs)
	}
	for _, c := range rt.Calls {
		if strings.HasPrefix(c, "start ") {
			t.Fatalf("started an adopted container: %v", rt.Calls)
		}
	}
	rt.SetDetail(id, func(in *runtime.Inspected) { in.Running = true })
	if evs, _ := s.pass(context.Background(), rt, rt, a); len(evs) != 1 || evs[0].Kind != KindAdoptedDown+".resolved" {
		t.Fatalf("recovered: %+v", evs)
	}
}

// A stopped container shows no published ports: that is "down", not drift,
// and a spec is never recorded from a stopped container.
func TestAdoptedStoppedIsNotDrift(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	rt.SetDetail(id, func(in *runtime.Inspected) { in.Ports = []string{"127.0.0.1:5432->5432/tcp"} })
	spec := &plan.AdoptedSpec{ImageID: "sha256:pg16", Env: []string{"POSTGRES_DB=app"},
		Mounts: []string{"pgdata:/var/lib/postgresql/data"}, Ports: []string{"127.0.0.1:5432->5432/tcp"}}
	s := &adoptState{}
	s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, spec)})
	rt.SetDetail(id, func(in *runtime.Inspected) { in.Running, in.Ports = false, nil })
	evs, seen := s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, spec)})
	if len(evs) != 1 || evs[0].Kind != KindAdoptedDown {
		t.Fatalf("stopped: %+v", evs)
	}
	if _, ok := seen["legacy-db-1"]; ok {
		t.Fatal("a stopped container's spec was reported for recording")
	}
}

// Found again by Compose labels: a running container wins over a stopped
// duplicate, and a one-off (docker compose run) container is never taken.
func TestAdoptedFindPrefersTheRealOne(t *testing.T) {
	rt := runtime.NewFake()
	labels := func(extra map[string]string) map[string]string {
		l := map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": "db"}
		for k, v := range extra {
			l[k] = v
		}
		return l
	}
	rt.AddInspected(runtime.Inspected{ID: "aaa-oneoff", Name: "legacy-db-run-1", Running: true, ImageID: "sha256:x",
		Labels: labels(map[string]string{"com.docker.compose.oneoff": "True"})})
	rt.AddInspected(runtime.Inspected{ID: "bbb-stopped", Name: "legacy-db-old", Running: false, ImageID: "sha256:x", Labels: labels(nil)})
	rt.AddInspected(runtime.Inspected{ID: "ccc-real", Name: "legacy-db-2", Running: true, ImageID: "sha256:x", Labels: labels(nil)})
	a := adoptedDB("gone-id", nil)
	a.Name = "legacy-db-1" // renamed on recreation: only the labels find it
	for range 5 {          // map order must not matter
		in, err := find(context.Background(), rt, rt, a)
		if err != nil || in.ID != "ccc-real" {
			t.Fatalf("found %q, %v", in.ID, err)
		}
	}
}

// Neither a reconcile pass (with an empty plan or one adopting it) nor the
// cleanup of removed services' versions touches an adopted container.
func TestAdoptedSurvivesReconcileAndCleanup(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	opts := Options{HealthTimeout: time.Second, PollEvery: 10 * time.Millisecond, StopTimeout: time.Second}
	p := plan.Plan{Revision: 1, Adopted: []plan.Adopted{adoptedDB(id, nil)}}
	NewReconciler(rt, opts).Pass(context.Background(), p, PassOptions{})
	NewReconciler(rt, opts).Pass(context.Background(), plan.Plan{Revision: 2}, PassOptions{})
	if err := removeOrphanVersions(context.Background(), rt, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range rt.Calls {
		if strings.Contains(c, id) && !strings.HasPrefix(c, "connect ") && !strings.HasPrefix(c, "update ") {
			t.Fatalf("touched the adopted container: %v", rt.Calls)
		}
	}
	if o, ok := rt.Get(id); !ok || !o.Running {
		t.Fatalf("adopted container gone or stopped: %+v %v", o, ok)
	}
}

// A network that cannot be joined means apps cannot reach the database: it is
// reported once, and again when it works.
func TestAdoptedSettingsFailureReported(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	s := &adoptState{}
	pass := func() []string {
		evs, _ := s.pass(context.Background(), rt, rt, []plan.Adopted{adoptedDB(id, nil)})
		var out []string
		for _, e := range evs {
			out = append(out, e.Kind+" "+e.Message)
		}
		return out
	}
	rt.FailConnect("zyphron-shop", true)
	if got := pass(); len(got) != 1 || !strings.HasPrefix(got[0], KindAdoptedSettings+" ") || !strings.Contains(got[0], "zyphron-shop") {
		t.Fatalf("failure: %q", got)
	}
	if in, _ := rt.Inspect(context.Background(), id); in.MemoryMB != 512 {
		t.Fatal("a failed network kept the limits from applying")
	}
	if got := pass(); len(got) != 0 {
		t.Fatalf("reported twice: %q", got)
	}
	rt.FailConnect("zyphron-shop", false)
	if got := pass(); len(got) != 1 || !strings.HasPrefix(got[0], KindAdoptedSettings+".resolved ") {
		t.Fatalf("recovery: %q", got)
	}
}

// A container released and adopted again is reported afresh.
func TestAdoptedAgainStartsAfresh(t *testing.T) {
	rt := runtime.NewFake()
	id := legacyDB(rt)
	a := []plan.Adopted{adoptedDB(id, nil)}
	rt.Kill(id)
	s := &adoptState{}
	for i, list := range [][]plan.Adopted{a, a, nil, a} {
		evs, _ := s.pass(context.Background(), rt, rt, list)
		if want := []int{1, 0, 0, 1}[i]; len(evs) != want {
			t.Fatalf("pass %d: %+v", i, evs)
		}
	}
}

type startsRuntime struct {
	*runtime.Fake
	starts chan runtime.Started
}

func (r startsRuntime) Starts(context.Context) <-chan runtime.Started { return r.starts }

// `docker compose up` replaced an adopted app: it is back on Caddy's network at
// once, not with the next pass.
func TestReplacedAdoptedContainerIsConnectedAtOnce(t *testing.T) {
	rt := startsRuntime{runtime.NewFake(), make(chan runtime.Started)}
	id := legacyDB(rt.Fake)
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := (Store{Path: path}).Save(plan.Plan{Revision: 1, Adopted: []plan.Adopted{adoptedDB(id, nil)}}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run(ctx, Config{ServerURL: "http://127.0.0.1:1", StatePath: path, Interval: time.Hour, ReleaseTick: time.Hour, Runtime: rt})
	}()
	defer func() { stop(); <-done }()
	labels := map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": "db"}
	rt.starts <- runtime.Started{Name: "other", Labels: map[string]string{}} // received: the first pass is over
	rt.Kill(id)
	next := rt.AddInspected(runtime.Inspected{Name: "legacy-db-1", Image: "postgres:16", Running: true, Labels: labels})
	rt.starts <- runtime.Started{Name: "legacy-db-1", Labels: labels}
	rt.starts <- runtime.Started{Name: "other"} // received: the one before is dealt with
	if in, err := rt.Inspect(ctx, next); err != nil || !slices.Contains(in.Networks, "zyphron-shop") {
		t.Fatalf("%+v, %v", in.Networks, err)
	}
}

func TestIsAdopted(t *testing.T) {
	a := adoptedDB("x", nil)
	compose := func(service, oneOff string) runtime.Started {
		return runtime.Started{Name: "n", Labels: map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": service, "com.docker.compose.oneoff": oneOff}}
	}
	for want, ss := range map[bool][]runtime.Started{
		true:  {{Name: "legacy-db-1"}, compose("db", "False")},
		false: {{Name: "legacy-db-2"}, compose("web", "False"), compose("db", "True")},
	} {
		for _, s := range ss {
			if isAdopted(a, s) != want {
				t.Errorf("%+v: want %v", s, want)
			}
		}
	}
	if isAdopted(plan.Adopted{Name: "a"}, runtime.Started{Name: "b"}) {
		t.Error("containers without Compose labels are all the same")
	}
}
