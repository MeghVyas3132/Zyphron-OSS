package agent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

var fast = Options{HealthTimeout: 200 * time.Millisecond, PollEvery: 10 * time.Millisecond, StopTimeout: time.Second}

func twoServices(rev int64) plan.Plan {
	return plan.Plan{Revision: rev, Networks: []string{"zy"}, Containers: []plan.Container{
		{Service: "web", Name: "web", Image: "web:1", Networks: []string{"zy"}},
		{Service: "api", Name: "api", Image: "api:1"},
	}}
}

func managed(t *testing.T, rt *runtime.Fake) map[string][]runtime.Observed {
	t.Helper()
	obs, _ := rt.List(context.Background())
	out := map[string][]runtime.Observed{}
	for _, o := range obs {
		if o.Labels[LabelManaged] == "true" {
			out[o.Labels[LabelService]] = append(out[o.Labels[LabelService]], o)
		}
	}
	return out
}

func TestStartsMissing(t *testing.T) {
	rt := runtime.NewFake()
	res := ReconcileWith(context.Background(), rt, twoServices(1), fast)
	if len(res.Errors) != 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	m := managed(t, rt)
	if len(m["web"]) != 1 || !m["web"][0].Running || len(m["api"]) != 1 || !m["api"][0].Running {
		t.Fatalf("managed after reconcile: %+v", m)
	}
	if !rt.HasNetwork("zy") {
		t.Fatal("network zy not ensured")
	}
	slices.Sort(res.Started)
	if !slices.Equal(res.Started, []string{"api", "web"}) {
		t.Fatalf("Started = %v", res.Started)
	}
}

func TestNoopWhenInSync(t *testing.T) {
	rt := runtime.NewFake()
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	calls := len(rt.Calls)
	res := ReconcileWith(context.Background(), rt, twoServices(1), fast)
	if len(res.Started)+len(res.Replaced)+len(res.Removed)+len(res.Errors) != 0 {
		t.Fatalf("second reconcile not empty: %+v", res)
	}
	if len(rt.Calls) != calls {
		t.Fatalf("second reconcile made calls: %v", rt.Calls[calls:])
	}
}

func TestRestartsStoppedMatchingContainer(t *testing.T) {
	rt := runtime.NewFake()
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	id := managed(t, rt)["web"][0].ID
	_ = rt.Stop(context.Background(), id, 0)
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	if o, _ := rt.Get(id); !o.Running {
		t.Fatal("stopped container with matching spec was not started again")
	}
}

func TestReplaceStartsNewBeforeStoppingOld(t *testing.T) {
	rt := runtime.NewFake()
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	oldID := managed(t, rt)["web"][0].ID
	p := twoServices(2)
	p.Containers[0].Image = "web:2"
	mark := len(rt.Calls)
	res := ReconcileWith(context.Background(), rt, p, fast)
	if !slices.Contains(res.Replaced, "web") {
		t.Fatalf("Replaced = %v", res.Replaced)
	}
	calls := rt.Calls[mark:]
	startNew, stopOld := -1, -1
	for i, c := range calls {
		if strings.HasPrefix(c, "start ") && c != "start "+oldID && startNew < 0 {
			startNew = i
		}
		if c == "stop "+oldID {
			stopOld = i
		}
	}
	if startNew < 0 || stopOld < 0 || startNew > stopOld {
		t.Fatalf("want new started before old stopped, calls: %v", calls)
	}
	m := managed(t, rt)
	if len(m["web"]) != 1 || m["web"][0].Image != "web:2" {
		t.Fatalf("after replace: %+v", m["web"])
	}
}

func TestFailedPullKeepsOldRunning(t *testing.T) {
	rt := runtime.NewFake()
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	oldID := managed(t, rt)["web"][0].ID
	rt.FailPull("web:2")
	p := twoServices(2)
	p.Containers[0].Image = "web:2"
	p.Containers = append(p.Containers, plan.Container{Service: "worker", Name: "worker", Image: "worker:1"})
	res := ReconcileWith(context.Background(), rt, p, fast)
	if res.Errors["web"] == nil {
		t.Fatalf("no error recorded for web: %+v", res)
	}
	if o, ok := rt.Get(oldID); !ok || !o.Running {
		t.Fatal("old web container not kept running")
	}
	if m := managed(t, rt); len(m["worker"]) != 1 || !m["worker"][0].Running {
		t.Fatal("other services were not reconciled after a failure")
	}
}

func TestFailedStartRemovesNewKeepsOld(t *testing.T) {
	rt := runtime.NewFake()
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	oldID := managed(t, rt)["web"][0].ID
	rt.FailStart("web:2")
	p := twoServices(2)
	p.Containers[0].Image = "web:2"
	res := ReconcileWith(context.Background(), rt, p, fast)
	if res.Errors["web"] == nil {
		t.Fatal("no error recorded")
	}
	m := managed(t, rt)
	if len(m["web"]) != 1 || m["web"][0].ID != oldID || !m["web"][0].Running {
		t.Fatalf("want only the old container running, got %+v", m["web"])
	}
}

func TestUnhealthyNewIsRolledBack(t *testing.T) {
	rt := runtime.NewFake()
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	oldID := managed(t, rt)["web"][0].ID
	rt.Unhealthy("web:2")
	p := twoServices(2)
	p.Containers[0].Image = "web:2"
	res := ReconcileWith(context.Background(), rt, p, fast)
	if res.Errors["web"] == nil || !strings.Contains(res.Errors["web"].Error(), "healthy") {
		t.Fatalf("want health error, got %v", res.Errors["web"])
	}
	if m := managed(t, rt); len(m["web"]) != 1 || m["web"][0].ID != oldID {
		t.Fatalf("want old container kept, got %+v", m["web"])
	}
}

func TestRemovesManagedNotInPlan(t *testing.T) {
	rt := runtime.NewFake()
	ReconcileWith(context.Background(), rt, twoServices(1), fast)
	p := twoServices(2)
	p.Containers = p.Containers[:1]
	res := ReconcileWith(context.Background(), rt, p, fast)
	if !slices.Equal(res.Removed, []string{"api"}) {
		t.Fatalf("Removed = %v", res.Removed)
	}
	if len(managed(t, rt)["api"]) != 0 {
		t.Fatal("api still present")
	}
}

func TestIgnoresForeignContainers(t *testing.T) {
	rt := runtime.NewFake()
	foreign := rt.Add(runtime.Observed{Name: "web", Image: "nginx", Running: true, Labels: map[string]string{"com.docker.compose.project": "legacy"}})
	unlabeledAPI := rt.Add(runtime.Observed{Name: "api", Image: "old-api", Running: true})
	res := ReconcileWith(context.Background(), rt, twoServices(1), fast)
	if len(res.Errors) != 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	for _, id := range []string{foreign, unlabeledAPI} {
		o, ok := rt.Get(id)
		if !ok || !o.Running {
			t.Fatalf("foreign container %s was touched", id)
		}
	}
	for _, c := range rt.Calls {
		if strings.HasSuffix(c, " "+foreign) || strings.HasSuffix(c, " "+unlabeledAPI) {
			t.Fatalf("call touched a foreign container: %s", c)
		}
	}
	// An empty plan removes nothing foreign either.
	ReconcileWith(context.Background(), rt, plan.Plan{Revision: 2}, fast)
	if _, ok := rt.Get(foreign); !ok {
		t.Fatal("empty plan removed a foreign container")
	}
}
