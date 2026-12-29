package release

import (
	"context"
	"slices"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// The memory the plan allows after a raise reaches the copies that run, in place.
func TestRaisedMemoryReachesRunningCopies(t *testing.T) {
	h := newHarness(t)
	s := svc(plan.StrategyBlueGreen, 2)
	s.Stable.Container.MemoryMB = 256
	h.step(s)
	memory := func() (mb []int) {
		obs, _ := h.rt.List(context.Background())
		for _, o := range obs {
			in, _ := h.rt.Inspect(context.Background(), o.ID)
			mb = append(mb, in.MemoryMB)
		}
		return mb
	}
	raised := *s.Stable
	raised.Container.MemoryMB = 384
	s.Stable = &raised
	h.step(s)
	if got := memory(); !slices.Equal(got, []int{384, 384}) {
		t.Fatalf("memory %v after the raise", got)
	}
	calls := len(h.rt.Calls)
	h.step(s)
	lowered := raised
	lowered.Container.MemoryMB = 128
	s.Stable = &lowered
	h.step(s) // the kernel would kill what uses more: a lower limit waits for a release
	if got := memory(); len(h.rt.Calls) != calls || !slices.Equal(got, []int{384, 384}) || h.running("r1") != 2 {
		t.Fatalf("memory %v, calls %v", got, h.rt.Calls[calls:])
	}
	// During a release too, whose stable version is pinned.
	s.Stable = &raised
	s.Candidate = ver("r2", "web:2")
	s.Candidate.Container.MemoryMB = 384
	h.until(s, KindStep)
	stable, cand := raised, *s.Candidate
	stable.Container.MemoryMB, cand.Container.MemoryMB = 576, 576
	s.Stable, s.Candidate = &stable, &cand
	h.step(s)
	if got := memory(); !slices.Equal(got, []int{576, 576, 576, 576}) {
		t.Fatalf("memory %v after a raise during a release", got)
	}
}
