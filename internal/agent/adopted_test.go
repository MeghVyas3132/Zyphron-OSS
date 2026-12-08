package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
	if o := seen["legacy-db-1"]; o.ID != id || o.Spec.ImageID != "sha256:pg16" || len(o.Spec.Mounts) != 1 {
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
