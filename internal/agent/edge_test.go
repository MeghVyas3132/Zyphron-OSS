package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func edgeNetworks(t *testing.T, rt *runtime.Fake) []string {
	t.Helper()
	obs, _ := rt.List(context.Background())
	for _, o := range obs {
		if isEdge(o, DefaultEdge) {
			return o.Networks
		}
	}
	t.Fatal("no Caddy")
	return nil
}

// Caddy joins new project networks live: a new project must not recreate it.
// A Caddy created later starts on all of them.
func TestEdgeJoinsProjectNetworks(t *testing.T) {
	ctx := context.Background()
	rt := runtime.NewFake()
	caddy := plan.Container{Service: DefaultEdge, Name: DefaultEdge, Image: "caddy:1", System: true, Networks: []string{"zyphron"}}
	p := plan.Plan{Networks: []string{"zyphron"}, Containers: []plan.Container{caddy}}
	pass := func(join ...string) Result {
		p.ProjectNetworks = join
		return NewReconciler(rt, Options{HealthTimeout: 1, PollEvery: 1}).Pass(ctx, p, PassOptions{Join: map[string][]string{DefaultEdge: join}})
	}
	pass("zyphron-app-a")
	if n := edgeNetworks(t, rt); !slices.Equal(n, []string{"zyphron", "zyphron-app-a"}) {
		t.Fatalf("a new Caddy starts on %v", n)
	}
	if res := pass("zyphron-app-a", "zyphron-app-b"); len(res.Replaced)+len(res.Started) != 0 || !rt.HasNetwork("zyphron-app-b") {
		t.Fatalf("a new project recreated Caddy: %+v", res)
	}
	if err := connectEdge(ctx, rt, DefaultEdge, p.ProjectNetworks); err != nil {
		t.Fatal(err)
	}
	if n := edgeNetworks(t, rt); !slices.Contains(n, "zyphron-app-b") {
		t.Fatalf("not connected: %v", n)
	}
	calls := len(rt.Calls)
	if err := connectEdge(ctx, rt, DefaultEdge, p.ProjectNetworks); err != nil || len(rt.Calls) != calls {
		t.Fatalf("connected again: %v %v", rt.Calls[calls:], err)
	}
	// One network that fails does not keep Caddy off the others.
	rt.FailConnect("zyphron-app-c", true)
	if err := connectEdge(ctx, rt, DefaultEdge, []string{"zyphron-app-c", "zyphron-app-d"}); err == nil {
		t.Fatal("the failure is not reported")
	}
	if n := edgeNetworks(t, rt); !slices.Contains(n, "zyphron-app-d") {
		t.Fatalf("one failure stopped the rest: %v", n)
	}
	// An app cannot pass for Caddy by its service name.
	if isEdge(runtime.Observed{Name: "x", Labels: map[string]string{LabelService: DefaultEdge}}, DefaultEdge) {
		t.Fatal("a container without the system label counts as Caddy")
	}
}

func TestPruneNetworks(t *testing.T) {
	ctx := context.Background()
	rt := runtime.NewFake()
	for _, n := range []string{"zyphron", "app-keep", "app-gone", "app-busy", "extra"} {
		_ = rt.EnsureNetwork(ctx, n)
	}
	rt.Add(runtime.Observed{Name: DefaultEdge, Running: true, Networks: []string{"zyphron", "app-keep", "app-gone", "app-busy"}})
	rt.Add(runtime.Observed{Name: "old", Networks: []string{"app-busy"}}) // stopped: it could not start without its network
	p := plan.Plan{Networks: []string{"zyphron"}, ProjectNetworks: []string{"app-keep"}, Services: []plan.Service{
		{Stable: &plan.Version{Container: plan.Container{Networks: []string{"extra"}}}}}}
	if err := pruneNetworks(ctx, rt, DefaultEdge, p); err != nil {
		t.Fatal(err)
	}
	if got, _ := rt.ManagedNetworks(ctx); !slices.Equal(got, []string{"app-busy", "app-keep", "extra", "zyphron"}) {
		t.Fatalf("left %v", got)
	}
	if n := edgeNetworks(t, rt); slices.Contains(n, "app-gone") || !slices.Contains(n, "app-busy") {
		t.Fatalf("Caddy on %v", n)
	}
}
