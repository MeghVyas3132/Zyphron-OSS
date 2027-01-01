package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// waitUntil polls ok for up to 10 s (slow CI runners under -race).
func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// runAgent runs the agent until the test ends.
func runAgent(t *testing.T, c Config) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = Run(ctx, c); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// A server answering garbage does not stop the agent: it keeps polling and
// applies the next good plan.
func TestMalformedPlanIsSurvived(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agent/plan" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) <= 3 {
			_, _ = w.Write([]byte(`{"revision": "seven", "containers": [`))
			return
		}
		_ = json.NewEncoder(w).Encode(validPlan(5))
	}))
	t.Cleanup(srv.Close)
	rt := runtime.NewFake()
	runAgent(t, cfg(t, srv.URL, rt, &recordingProxy{}))
	waitUntil(t, "the good plan applied", func() bool { return imageOf(t, rt, "web") == "traefik/whoami:v1.10" })
	if calls.Load() < 4 {
		t.Fatalf("plan requests %d", calls.Load())
	}
}

// A server that accepts connections and never answers does not stop the
// agent from running the plan it stored.
func TestHungServerDoesNotBlockTheStoredPlan(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(hang); srv.Close() })
	c := cfg(t, srv.URL, runtime.NewFake(), &recordingProxy{})
	if err := (Store{Path: c.StatePath}).Save(validPlan(3)); err != nil {
		t.Fatal(err)
	}
	rt := c.Runtime.(*runtime.Fake)
	runAgent(t, c)
	waitUntil(t, "the stored plan applied", func() bool { return imageOf(t, rt, "web") == "traefik/whoami:v1.10" })
}

// failingProxy refuses the first n configs.
type failingProxy struct {
	mu    sync.Mutex
	n     int
	calls int
	ok    bool
}

func (f *failingProxy) Apply(context.Context, []plan.Route) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.n {
		return errors.New("caddy: connection refused")
	}
	f.ok = true
	return nil
}

func (f *failingProxy) applied() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.ok }

// A proxy that refuses the config (Caddy restarting) is retried until it
// takes it, without a new plan.
func TestProxyRetriedUntilApplied(t *testing.T) {
	srv, _ := planServer(t, http.StatusOK, validPlan(4))
	px := &failingProxy{n: 3}
	runAgent(t, cfg(t, srv.URL, runtime.NewFake(), px))
	waitUntil(t, "routes applied after failures", px.applied)
}

// killed reports OOM kills of a service as Docker would.
type killed struct {
	*runtime.Fake
	kills chan runtime.OOMKill
}

func (k killed) OOMKills(ctx context.Context) <-chan runtime.OOMKill {
	out := make(chan runtime.OOMKill)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case o := <-k.kills:
				select {
				case out <- o:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// The server is asked for more memory for an app that keeps being killed. While
// it hangs, what ends meanwhile is started again all the same.
func TestAHangingServerDoesNotHoldUpRepairs(t *testing.T) {
	asked := make(chan struct{}, 1)
	p := validPlan(5)
	p.Services = []plan.Service{{Project: "shop", Name: "api", Port: 8080, Stable: &plan.Version{ReleaseID: "r1",
		Container: plan.Container{Image: "api:1", MemoryMB: 64}}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/agent/plan":
			_ = json.NewEncoder(w).Encode(p)
			time.Sleep(10 * time.Millisecond)
		case "/v1/agent/resources":
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case asked <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	rt := killed{runtime.NewFake(), make(chan runtime.OOMKill)}
	c := cfg(t, srv.URL, rt, &recordingProxy{})
	c.Headroom = func() int { return 4096 }
	runAgent(t, c)
	waitUntil(t, "the plan applied", func() bool { return imageOf(t, rt.Fake, "web") != "" })
	for range 3 {
		rt.kills <- runtime.OOMKill{Service: "shop-api", At: time.Now()}
	}
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the server was not asked for memory")
	}
	obs, _ := rt.List(context.Background())
	for _, o := range obs {
		if o.Labels[LabelService] == "web" {
			_ = rt.Remove(context.Background(), o.ID)
		}
	}
	began := time.Now() // the request gives up after ten seconds
	waitUntil(t, "web started again", func() bool { return imageOf(t, rt.Fake, "web") != "" })
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("web was started again only after %s", took)
	}
}
