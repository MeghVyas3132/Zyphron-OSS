package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

type recordingProxy struct {
	mu     sync.Mutex
	routes [][]plan.Route
}

func (r *recordingProxy) Apply(_ context.Context, routes []plan.Route) error {
	r.mu.Lock()
	r.routes = append(r.routes, routes)
	r.mu.Unlock()
	return nil
}

func (r *recordingProxy) calls() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.routes) }

// planServer serves a fixed response for the plan endpoint and records status posts.
func planServer(t *testing.T, code int, body any) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var statuses atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer agent-t" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/agent/status":
			statuses.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/v1/agent/plan":
			if code == http.StatusOK {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(body)
				return
			}
			time.Sleep(20 * time.Millisecond)
			w.WriteHeader(code)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &statuses
}

func cfg(t *testing.T, url string, rt runtime.Runtime, px ProxyApplier) Config {
	return Config{
		ServerURL: url, Token: "agent-t", StatePath: filepath.Join(t.TempDir(), "plan.json"),
		Interval: 30 * time.Millisecond, Runtime: rt, Proxy: px, Reconcile: fast,
		RetryMin: 10 * time.Millisecond, RetryMax: 50 * time.Millisecond,
	}
}

func runFor(t *testing.T, c Config, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if err := Run(ctx, c); err != nil && ctx.Err() == nil {
		t.Fatalf("run: %v", err)
	}
}

func imageOf(t *testing.T, rt *runtime.Fake, svc string) string {
	m := managed(t, rt)[svc]
	if len(m) != 1 {
		return ""
	}
	return m[0].Image
}

func TestAgentAppliesPlanFromServer(t *testing.T) {
	rt, px := runtime.NewFake(), &recordingProxy{}
	srv, statuses := planServer(t, http.StatusOK, validPlan(4))
	c := cfg(t, srv.URL, rt, px)
	// Run until the agent has applied the plan and reported, not for a fixed
	// time: a slow CI machine under -race needs longer than a laptop.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = Run(ctx, c); close(done) }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if px.calls() > 0 && statuses.Load() > 0 {
			break
		}
	}
	cancel()
	<-done
	if imageOf(t, rt, "web") != "traefik/whoami:v1.10" {
		t.Fatalf("plan not applied: %+v", managed(t, rt))
	}
	if p, ok, _ := (Store{Path: c.StatePath}).Load(); !ok || p.Revision != 4 {
		t.Fatalf("plan not persisted: %+v %v", p, ok)
	}
	if px.calls() == 0 || statuses.Load() == 0 {
		t.Fatalf("proxy calls %d, status posts %d", px.calls(), statuses.Load())
	}
}

func TestAgentKeepsLastPlanWhenServerDown(t *testing.T) {
	rt := runtime.NewFake()
	srv, _ := planServer(t, http.StatusInternalServerError, nil)
	c := cfg(t, srv.URL, rt, nil)
	if err := (Store{Path: c.StatePath}).Save(validPlan(3)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { _ = Run(ctx, c); close(done) }()

	deadline := time.Now().Add(300 * time.Millisecond)
	for imageOf(t, rt, "web") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	m := managed(t, rt)["web"]
	if len(m) != 1 {
		t.Fatal("stored plan was not applied while the server was down")
	}
	rt.Kill(m[0].ID) // like `docker rm -f`
	deadline = time.Now().Add(250 * time.Millisecond)
	for imageOf(t, rt, "web") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if imageOf(t, rt, "web") == "" {
		t.Fatal("killed container was not recreated from the stored plan")
	}
	cancel()
	<-done
}

func TestAgentIgnoresLowerRevision(t *testing.T) {
	rt := runtime.NewFake()
	older := validPlan(3)
	older.Containers[0].Image = "old:1"
	srv, _ := planServer(t, http.StatusOK, older)
	c := cfg(t, srv.URL, rt, nil)
	if err := (Store{Path: c.StatePath}).Save(validPlan(5)); err != nil {
		t.Fatal(err)
	}
	runFor(t, c, 250*time.Millisecond)
	if got := imageOf(t, rt, "web"); got != "traefik/whoami:v1.10" {
		t.Fatalf("lower revision applied: image %q", got)
	}
	if p, _, _ := (Store{Path: c.StatePath}).Load(); p.Revision != 5 {
		t.Fatalf("stored revision = %d, want 5", p.Revision)
	}
}

func TestAgentIgnoresInvalidPlanFromServer(t *testing.T) {
	rt := runtime.NewFake()
	bad := validPlan(9)
	bad.Containers[0].Image = ""
	srv, _ := planServer(t, http.StatusOK, bad)
	c := cfg(t, srv.URL, rt, nil)
	if err := (Store{Path: c.StatePath}).Save(validPlan(2)); err != nil {
		t.Fatal(err)
	}
	runFor(t, c, 250*time.Millisecond)
	if p, _, _ := (Store{Path: c.StatePath}).Load(); p.Revision != 2 {
		t.Fatalf("invalid plan stored: revision %d", p.Revision)
	}
	if imageOf(t, rt, "web") != "traefik/whoami:v1.10" {
		t.Fatal("stored plan not enforced")
	}
}

func TestAgentStartsWithCorruptStateFile(t *testing.T) {
	rt := runtime.NewFake()
	srv, _ := planServer(t, http.StatusOK, validPlan(1))
	c := cfg(t, srv.URL, rt, nil)
	if err := writeFile(c.StatePath, `{"revision":`); err != nil {
		t.Fatal(err)
	}
	runFor(t, c, 300*time.Millisecond)
	if imageOf(t, rt, "web") == "" {
		t.Fatal("agent did not recover from a corrupt state file by fetching from the server")
	}
}

// The keeper's failure of Zyphron's own server is emailed by the agent itself
// and marked, so the server (which may be the broken one) need not; an email
// that fails is left to the server.
func TestKeeperEventsEmailedByTheAgent(t *testing.T) {
	var sent []string
	send := func(_ context.Context, e release.Event) error {
		sent = append(sent, e.ID)
		if e.ID == "4" {
			return errors.New("smtp down")
		}
		return nil
	}
	evs := []release.Event{
		{ID: "1", Service: "zyphron-server", Kind: release.KindStep},
		{ID: "2", Service: "zyphron-server", Kind: release.KindRolledBack, Message: "keeper: the agent's long-poll..."},
		{ID: "3", Service: "demo-web", Kind: release.KindFailed},
		{ID: "4", Service: "zyphron-server", Kind: release.KindFailed},
	}
	self := map[string]bool{"zyphron-server": true}
	out := emailSelf(context.Background(), evs, self, send)
	if strings.Join(sent, ",") != "2,4" || !out[1].Notified || out[0].Notified || out[2].Notified || out[3].Notified {
		t.Fatalf("sent %v, out %+v", sent, out)
	}
	if evs[1].Notified {
		t.Fatal("the caller's events were changed")
	}
	if out := emailSelf(context.Background(), evs, self, nil); out[1].Notified {
		t.Fatal("marked as emailed with no mailer")
	}
}

// Unchanged routes are applied again every ProxyRecheck (Caddy ignores an
// identical config), so a Caddy that lost its config gets it back; within
// the period they are not re-sent on every pass.
func TestAgentReappliesUnchangedRoutes(t *testing.T) {
	rt, px := runtime.NewFake(), &recordingProxy{}
	srv, _ := planServer(t, http.StatusOK, validPlan(4))
	c := cfg(t, srv.URL, rt, px)
	c.ProxyRecheck = 200 * time.Millisecond
	runFor(t, c, 1100*time.Millisecond)
	if n := px.calls(); n < 3 || n > 8 {
		t.Fatalf("routes applied %d times in 1.1 s with a 200 ms recheck (passes every 30 ms)", n)
	}
}
