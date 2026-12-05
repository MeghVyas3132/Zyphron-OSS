package resources

import (
	"context"
	"fmt"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

const mb = uint64(1) << 20

func TestBallastShrinksAsUsageGrows(t *testing.T) {
	b := Ballast{FloorPercent: 25} // 6 GB of 24
	for _, c := range []struct{ used, want uint64 }{
		{2 * gb, 4 * gb},
		{5 * gb, 1 * gb},
		{6*gb - 50*mb, 0}, // under 64 MB: nothing
		{7 * gb, 0},
	} {
		// The ballast's own memory is not usage: 4 GB of it is held now.
		avail := 24*gb - c.used - 4*gb
		if got := b.Size(24*gb, avail, 4*gb); got != c.want {
			t.Fatalf("real use %d MB: size %d MB, want %d MB", c.used/mb, got/mb, c.want/mb)
		}
	}
	if got := b.Size(24*gb, 22*gb-100*mb, 0); got != 4*gb-128*mb { // 3996 MB, down to a multiple of 64 MB
		t.Fatalf("rounding: %d MB", got/mb)
	}
}

func TestBallastReleasedUnderPressure(t *testing.T) {
	b := Ballast{FloorPercent: 25}
	if got := b.Size(24*gb, 2*gb, 4*gb); got != 0 { // 8 % available
		t.Fatalf("under pressure: %d MB", got/mb)
	}
}

func TestBallastOffByDefault(t *testing.T) {
	rt := &fakeRT{}
	b := Ballast{Runtime: rt}
	if got := b.Size(24*gb, 20*gb, 0); got != 0 {
		t.Fatalf("off: %d", got)
	}
	if err := b.Apply(context.Background(), 0); err != nil || len(rt.created) != 0 {
		t.Fatalf("off: %v, created %v", err, rt.created)
	}
}

func TestBallastRecreatedOnlyOnBigMoves(t *testing.T) {
	rt := &fakeRT{}
	b := Ballast{Runtime: rt, FloorPercent: 25, Binary: "/usr/local/bin/zyphron"}
	ctx := context.Background()
	step := func(size uint64, created, removed int) {
		t.Helper()
		if err := b.Apply(ctx, size); err != nil {
			t.Fatal(err)
		}
		if len(rt.created) != created || rt.removed != removed {
			t.Fatalf("size %d MB: created %d, removed %d", size/mb, len(rt.created), rt.removed)
		}
	}
	step(4*gb, 1, 0)
	c := rt.created[0]
	if c.Name != BallastName || c.OOMScoreAdj != 1000 || c.MemoryMB != 4096+16 || c.Restart != "no" ||
		fmt.Sprint(c.Command) != fmt.Sprint([]string{"/zyphron", "ballast", fmt.Sprint(4 * gb)}) ||
		len(c.Volumes) != 1 || c.Volumes[0].Source != "/usr/local/bin/zyphron" || !c.Volumes[0].ReadOnly {
		t.Fatalf("ballast container %+v", c)
	}
	step(4*gb+100*mb, 1, 0) // under 256 MB of change: kept
	step(3*gb, 2, 1)        // recreated
	step(0, 2, 2)           // released
}

type fakeRT struct {
	created []plan.Container
	removed int
	live    []runtime.Observed
}

func (f *fakeRT) List(context.Context) ([]runtime.Observed, error) { return f.live, nil }
func (f *fakeRT) HasImage(context.Context, string) (bool, error)   { return true, nil }
func (f *fakeRT) Pull(context.Context, string) error               { return nil }
func (f *fakeRT) Create(_ context.Context, c plan.Container, labels map[string]string) (string, error) {
	f.created = append(f.created, c)
	id := fmt.Sprint("c", len(f.created))
	f.live = append(f.live, runtime.Observed{ID: id, Name: c.Name, Labels: labels, Running: true})
	return id, nil
}
func (f *fakeRT) Start(context.Context, string) error { return nil }
func (f *fakeRT) Remove(_ context.Context, id string) error {
	f.removed++
	for i, o := range f.live {
		if o.ID == id {
			f.live = append(f.live[:i], f.live[i+1:]...)
			break
		}
	}
	return nil
}

// Each tick sizes the ballast from the host's memory, not counting the
// ballast itself.
func TestBallastTick(t *testing.T) {
	rt := &fakeRT{}
	h := &fakeHost{total: 24 * gb, avail: 22 * gb}
	b := Ballast{Runtime: rt, FloorPercent: 25, Binary: "/z"}
	if err := b.Tick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if len(rt.created) != 1 || rt.created[0].MemoryMB != 4096+16 {
		t.Fatalf("first tick %+v", rt.created)
	}
	h.avail = 18 * gb // the 4 GB ballast now counts in "used"; real use unchanged
	if err := b.Tick(context.Background(), h); err != nil || len(rt.created) != 1 || rt.removed != 0 {
		t.Fatalf("steady: %v, created %d, removed %d", err, len(rt.created), rt.removed)
	}
}
