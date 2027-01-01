package agent

import (
	"context"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// A start that failed on a full disk can leave a container Docker never starts
// again. Zyphron's own parts are made anew then, and soon after there is room:
// without Caddy every site is down.
func TestSystemContainerThatCannotStartIsMadeAnew(t *testing.T) {
	rt := runtime.NewFake()
	rt.AddImage("caddy:1")
	now := time.Unix(1000, 0)
	r := NewReconciler(rt, fast)
	r.o.BackoffMin, r.o.BackoffMax = time.Minute, 30*time.Minute
	r.now = func() time.Time { return now }
	p := plan.Plan{Containers: []plan.Container{{Service: "caddy", Name: "caddy", Image: "caddy:1", System: true}}}
	pass := func() Result {
		now = now.Add(15 * time.Second)
		return r.Pass(context.Background(), p, PassOptions{})
	}
	only := func() runtime.Observed {
		t.Helper()
		obs, _ := rt.List(context.Background())
		if len(obs) != 1 {
			t.Fatalf("containers: %+v", obs)
		}
		return obs[0]
	}
	pass()
	first := only()
	_ = rt.Stop(context.Background(), first.ID, 0)
	rt.BreakContainer(first.ID)
	for range 2 {
		if res := pass(); res.Errors["caddy"] == nil || only().ID != first.ID {
			t.Fatalf("a start may fail for a moment: %v", res.Errors)
		}
	}
	pass()
	if o := only(); o.ID == first.ID || !o.Running {
		t.Fatalf("not made anew: %+v", o)
	}
	// However long it failed, the next pass tries again.
	rt.FailStart("caddy:1")
	_ = rt.Stop(context.Background(), only().ID, 0)
	for range 40 {
		pass()
	}
	rt.RecoverStart("caddy:1")
	pass()
	if o := only(); !o.Running {
		t.Fatalf("still waiting after the disk has room: %+v", o)
	}
}

// Without its image a container cannot be made again: it stays.
func TestContainerWithoutItsImageIsKept(t *testing.T) {
	rt := runtime.NewFake()
	r := NewReconciler(rt, fast)
	c := plan.Container{Service: "caddy", Name: "caddy", Image: "caddy:1", System: true}
	id := rt.Add(runtime.Observed{Name: "caddy", Image: "caddy:1", Labels: map[string]string{
		LabelManaged: "true", LabelService: "caddy", LabelSystem: "true", LabelSpec: c.SpecHash()}})
	rt.BreakContainer(id)
	now := time.Unix(1000, 0)
	r.now = func() time.Time { now = now.Add(time.Hour); return now }
	for range 6 {
		r.Pass(context.Background(), plan.Plan{Containers: []plan.Container{c}}, PassOptions{})
	}
	if _, ok := rt.Get(id); !ok {
		t.Fatal("removed a container that cannot be made again")
	}
}
