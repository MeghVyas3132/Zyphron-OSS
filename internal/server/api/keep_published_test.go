package api

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// fullDisk refuses new plans while it is full.
type fullDisk struct {
	*fakeStore
	full atomic.Bool
}

func (f *fullDisk) PutPlan(ctx context.Context, p plan.Plan) (int64, error) {
	if f.full.Load() {
		return 0, errors.New("no space left on device")
	}
	return f.fakeStore.PutPlan(ctx, p)
}

// A release that was saved while its plan could not be stored reaches the
// agent once it can, without the owner changing something else.
func TestAReleaseSavedOnAFullDiskStillStarts(t *testing.T) {
	st := &fullDisk{fakeStore: newFake()}
	m := &memModel{store: st.fakeStore, snap: compile.Snapshot{Projects: []compile.Project{{Name: "shop",
		Services: []compile.Service{{Name: "web", Port: 80, Replicas: 1}}}}}}
	h, rel := NewServer(Config{Store: st, Model: m, Base: compile.Base{Domain: "zyphron.example", Network: "zyphron", DefaultMemoryMB: 256}})
	if err := rel.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	st.full.Store(true)
	if rec := do(t, h, "POST", "/v1/projects/shop/services/web/deploy", "owner-t", `{"image":"shop:2"}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	go rel.KeepPublished(t.Context(), 5*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	st.full.Store(false)
	started := func() bool {
		p, err := m.LatestPlan(t.Context())
		return err == nil && len(p.Services) == 1 && p.Services[0].Candidate != nil
	}
	for end := time.Now().Add(2 * time.Second); !started(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the release never reached the agent's plan")
		}
	}
	st.mu.Lock()
	n := len(st.plans)
	st.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.plans) != n {
		t.Fatalf("goes on publishing: %d plans, then %d", n, len(st.plans))
	}
}
