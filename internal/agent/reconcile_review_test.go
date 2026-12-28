package agent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Tests for the Phase 0 final review findings (C1, I1–I5).

func seedManaged(rt *runtime.Fake, service, image string, system bool) string {
	labels := map[string]string{LabelManaged: "true", LabelService: service, LabelSpec: "old-spec"}
	if system {
		labels[LabelSystem] = "true"
	}
	return rt.Add(runtime.Observed{Name: service + "-old", Image: image, Labels: labels, Running: true})
}

// C1: with no server plan, only system containers may be touched.
func TestSystemOnlyPassNeverRemovesApps(t *testing.T) {
	rt := runtime.NewFake()
	app := seedManaged(rt, "web", "web:1", false)
	r := NewReconciler(rt, fast)
	sys, _ := MergeSystem(systemPlan(), plan.Plan{})
	res := r.Pass(context.Background(), sys, PassOptions{SystemOnly: true})
	if _, ok := rt.Get(app); !ok {
		t.Fatalf("app container removed by a system-only pass: %+v", res)
	}
	if imageOf(t, rt, "caddy") == "" {
		t.Fatal("system container not started")
	}
}

func TestSystemOnlyPassRemovesStaleSystemContainers(t *testing.T) {
	rt := runtime.NewFake()
	stale := seedManaged(rt, "old-system", "x:1", true)
	sys, _ := MergeSystem(systemPlan(), plan.Plan{})
	NewReconciler(rt, fast).Pass(context.Background(), sys, PassOptions{SystemOnly: true})
	if _, ok := rt.Get(stale); ok {
		t.Fatal("stale system container kept")
	}
}

// I1: an interrupted replacement keeps the healthy old container.
func TestCancelledReplacementKeepsOld(t *testing.T) {
	rt := runtime.NewFake()
	old := seedManaged(rt, "web", "web:1", false)
	rt.Unhealthy("web:2")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	p := plan.Plan{Containers: []plan.Container{{Service: "web", Name: "web", Image: "web:2"}}}
	NewReconciler(rt, Options{HealthTimeout: time.Second, PollEvery: 10 * time.Millisecond, StopTimeout: time.Second}).Pass(ctx, p, PassOptions{})
	if _, ok := rt.Get(old); !ok {
		t.Fatal("old container removed after an interrupted replacement")
	}
	if m := managed(t, rt)["web"]; len(m) != 1 {
		t.Fatalf("the unhealthy new container was left behind: %+v", m)
	}
}

func TestUnhealthyLeftoverMatchIsRemovedNotTheOld(t *testing.T) {
	rt := runtime.NewFake()
	old := seedManaged(rt, "web", "web:1", false)
	c := plan.Container{Service: "web", Name: "web", Image: "web:2"}
	rt.Unhealthy("web:2")
	leftover := rt.Add(runtime.Observed{Name: "web-new", Image: "web:2", Running: true,
		Labels: map[string]string{LabelManaged: "true", LabelService: "web", LabelSpec: c.SpecHash()}})
	NewReconciler(rt, fast).Pass(context.Background(), plan.Plan{Containers: []plan.Container{c}}, PassOptions{})
	if _, ok := rt.Get(old); !ok {
		t.Fatal("healthy old container removed in favour of an unhealthy leftover")
	}
	if _, ok := rt.Get(leftover); ok {
		t.Fatal("unhealthy leftover kept")
	}
}

// I2: a container must stay healthy for the settle period.
func TestCrashAfterStartIsNotHealthy(t *testing.T) {
	rt := runtime.NewFake()
	old := seedManaged(rt, "web", "web:1", false)
	rt.CrashAfter("web:2", 2) // healthy for two checks, then exits
	o := fast
	o.Settle = 50 * time.Millisecond
	p := plan.Plan{Containers: []plan.Container{{Service: "web", Name: "web", Image: "web:2"}}}
	res := NewReconciler(rt, o).Pass(context.Background(), p, PassOptions{})
	if res.Errors["web"] == nil {
		t.Fatal("a container that crashed after start was accepted")
	}
	if _, ok := rt.Get(old); !ok {
		t.Fatal("old container removed")
	}
}

// I3: old containers are retired only after the hook (proxy update) succeeds.
func TestRetireAfterHook(t *testing.T) {
	rt := runtime.NewFake()
	old := seedManaged(rt, "web-blue", "web:1", false)
	p := plan.Plan{Containers: []plan.Container{{Service: "web-green", Name: "web-green", Image: "web:2"}}}
	var oldAliveAtHook bool
	NewReconciler(rt, fast).Pass(context.Background(), p, PassOptions{BeforeRetire: func(context.Context) error {
		_, oldAliveAtHook = rt.Get(old)
		return nil
	}})
	if !oldAliveAtHook {
		t.Fatal("old service removed before the proxy was updated")
	}
	if _, ok := rt.Get(old); ok {
		t.Fatal("old service not retired after the hook")
	}
}

func TestNoRetireWhenHookFails(t *testing.T) {
	rt := runtime.NewFake()
	old := seedManaged(rt, "web-blue", "web:1", false)
	p := plan.Plan{Containers: []plan.Container{{Service: "web-green", Name: "web-green", Image: "web:2"}}}
	res := NewReconciler(rt, fast).Pass(context.Background(), p, PassOptions{BeforeRetire: func(context.Context) error {
		return errors.New("caddy down")
	}})
	if _, ok := rt.Get(old); !ok {
		t.Fatal("old service retired although the proxy was not updated")
	}
	if res.Errors["proxy"] == nil {
		t.Fatalf("hook failure not reported: %v", res.Errors)
	}
}

// I4: a failing service backs off instead of pulling every pass.
func TestFailingServiceBacksOff(t *testing.T) {
	rt := runtime.NewFake()
	rt.FailPull("bad:1")
	now := time.Unix(1000, 0)
	r := NewReconciler(rt, fast)
	r.now = func() time.Time { return now }
	p := plan.Plan{Containers: []plan.Container{{Service: "web", Name: "web", Image: "bad:1"}}}
	pulls := func() int { return strings.Count(strings.Join(rt.Calls, "\n"), "pull bad:1") }

	r.Pass(context.Background(), p, PassOptions{})
	res := r.Pass(context.Background(), p, PassOptions{})
	if pulls() != 1 {
		t.Fatalf("pulled %d times within the backoff", pulls())
	}
	if res.Errors["web"] == nil || !strings.Contains(res.Errors["web"].Error(), "retry") {
		t.Fatalf("backoff not reported: %v", res.Errors["web"])
	}
	now = now.Add(2 * time.Minute)
	r.Pass(context.Background(), p, PassOptions{})
	if pulls() != 2 {
		t.Fatalf("not retried after the backoff: %d pulls", pulls())
	}
	// A new spec is tried at once.
	p.Containers[0].Image = "bad:2"
	r.Pass(context.Background(), p, PassOptions{})
	if !strings.Contains(strings.Join(rt.Calls, "\n"), "pull bad:2") {
		t.Fatal("a changed spec waited for the old backoff")
	}
}

func TestPullOnlyWhenImageMissing(t *testing.T) {
	rt := runtime.NewFake()
	rt.AddImage("web:1")
	NewReconciler(rt, fast).Pass(context.Background(), plan.Plan{Containers: []plan.Container{{Service: "web", Name: "web", Image: "web:1"}}}, PassOptions{})
	if strings.Contains(strings.Join(rt.Calls, "\n"), "pull web:1") {
		t.Fatal("pulled an image that is already present")
	}
}

// I4/I5: host ports and named volumes are never started twice.
func TestHostPortChangeRequiresRecreate(t *testing.T) {
	rt := runtime.NewFake()
	old := seedManaged(rt, "caddy", "caddy:1", true)
	p := plan.Plan{Containers: []plan.Container{{Service: "caddy", Name: "caddy", Image: "caddy:2",
		Ports: []plan.Port{{Host: 80, Container: 80}}}}}
	res := NewReconciler(rt, fast).Pass(context.Background(), p, PassOptions{})
	if err := res.Errors["caddy"]; err == nil || !strings.Contains(err.Error(), "recreate") {
		t.Fatalf("want a recreate-required error, got %v", err)
	}
	if _, ok := rt.Get(old); !ok || strings.Contains(strings.Join(rt.Calls, "\n"), "create caddy") {
		t.Fatal("a second instance was created next to one holding the host port")
	}
}

func TestNamedVolumeChangeRequiresRecreate(t *testing.T) {
	rt := runtime.NewFake()
	old := seedManaged(rt, "db", "postgres:16", false)
	p := plan.Plan{Containers: []plan.Container{{Service: "db", Name: "db", Image: "postgres:17",
		Volumes: []plan.Mount{{Source: "dbdata", Target: "/var/lib/postgresql/data"}}}}}
	res := NewReconciler(rt, fast).Pass(context.Background(), p, PassOptions{})
	if res.Errors["db"] == nil {
		t.Fatal("two instances would share one data volume")
	}
	if _, ok := rt.Get(old); !ok {
		t.Fatal("stateful container touched")
	}
	// The owner opts in explicitly: stop the old one first, then start the new one.
	p.Containers[0].Update = plan.UpdateRecreate
	res = NewReconciler(rt, fast).Pass(context.Background(), p, PassOptions{})
	if len(res.Errors) != 0 {
		t.Fatalf("explicit recreate failed: %v", res.Errors)
	}
	calls := strings.Join(rt.Calls, "\n")
	stopped, created := strings.Index(calls, "stop "+old), strings.LastIndex(calls, "create db-")
	if stopped < 0 || created < 0 || stopped > created {
		t.Fatalf("recreate must stop the old instance before creating the new one:\n%s", calls)
	}
}

func TestBindMountIsNotStateful(t *testing.T) {
	rt := runtime.NewFake()
	seedManaged(rt, "web", "web:1", false)
	p := plan.Plan{Containers: []plan.Container{{Service: "web", Name: "web", Image: "web:2",
		Volumes: []plan.Mount{{Source: "/etc/zyphron/web", Target: "/config", ReadOnly: true}}}}}
	if res := NewReconciler(rt, fast).Pass(context.Background(), p, PassOptions{}); len(res.Errors) != 0 {
		t.Fatalf("bind mounts should allow start-before-stop: %v", res.Errors)
	}
}

// C1, agent level (the reviewer's probe): corrupt state + system components +
// server down must leave app containers alone.
func TestCorruptStateWithSystemComponentsKeepsApps(t *testing.T) {
	rt := runtime.NewFake()
	app := seedManaged(rt, "web", "web:1", false)
	srv, _ := planServer(t, 500, nil)
	c := cfg(t, srv.URL, rt, nil)
	c.System = systemPlan()
	if err := writeFile(c.StatePath, `{"revision":`); err != nil {
		t.Fatal(err)
	}
	runFor(t, c, 300*time.Millisecond)
	if _, ok := rt.Get(app); !ok {
		t.Fatalf("app container removed; calls: %v", rt.Calls)
	}
	if imageOf(t, rt, "caddy") == "" {
		t.Fatal("system components not enforced")
	}
}

// I9: the agent starts before its token exists, then picks the token up.
func TestAgentRunsBeforeTokenFileExists(t *testing.T) {
	rt := runtime.NewFake()
	srv, _ := planServer(t, 200, validPlan(4))
	c := cfg(t, srv.URL, rt, nil)
	c.Token = ""
	c.TokenFile = c.StatePath + ".token"
	c.RetryMax = 50 * time.Millisecond
	c.System = systemPlan()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { _ = Run(ctx, c); close(done) }()
	deadline := time.Now().Add(time.Second)
	for imageOf(t, rt, "caddy") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if imageOf(t, rt, "caddy") == "" {
		t.Fatal("system components not started without a token")
	}
	if imageOf(t, rt, "web") != "" {
		t.Fatal("fetched a plan without a token")
	}
	if err := writeFile(c.TokenFile, "agent-t\n"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(time.Second)
	for imageOf(t, rt, "web") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if imageOf(t, rt, "web") == "" {
		t.Fatal("token file was not picked up")
	}
	cancel()
	<-done
}

// I6: a 409 from the server is reported as ErrServerBehind, not as "unreachable".
func TestFetchPlan409IsServerBehind(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "agent holds revision 9", http.StatusConflict)
	}))
	defer srv.Close()
	_, _, err := (Client{BaseURL: srv.URL, Token: "t"}).FetchPlan(context.Background(), 9, 0)
	if !errors.Is(err, ErrServerBehind) {
		t.Fatalf("err = %v, want ErrServerBehind", err)
	}
}

// stopping cancels the agent's context while a container is being stopped, and
// like Docker refuses calls whose context is over.
type stopping struct {
	*runtime.Fake
	cancel context.CancelFunc
}

func (s stopping) Stop(ctx context.Context, id string, d time.Duration) error {
	s.cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Fake.Stop(ctx, id, d)
}
func (s stopping) Remove(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Fake.Remove(ctx, id)
}
func (s stopping) Create(ctx context.Context, c plan.Container, l map[string]string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.Fake.Create(ctx, c, l)
}
func (s stopping) Start(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Fake.Start(ctx, id)
}
func (s stopping) Healthy(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return s.Fake.Healthy(ctx, id)
}

// An agent stopped while it recreates Caddy must not leave the server without
// one: nothing else serves the sites until an agent runs again.
func TestStoppedAgentFinishesRecreate(t *testing.T) {
	p := plan.Plan{Containers: []plan.Container{{Service: "caddy", Name: "caddy", Image: "caddy:2",
		Update: plan.UpdateRecreate, Ports: []plan.Port{{Host: 80, Container: 80}}}}}
	rt := runtime.NewFake()
	seedManaged(rt, "caddy", "caddy:1", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	NewReconciler(stopping{rt, cancel}, fast).Pass(ctx, p, PassOptions{})
	list, _ := rt.List(context.Background())
	if len(list) != 1 || list[0].Image != "caddy:2" || !list[0].Running {
		t.Fatalf("want the new caddy running, have %+v", list)
	}
	// The next agent takes it as it is.
	res := NewReconciler(rt, fast).Pass(context.Background(), p, PassOptions{})
	if len(res.Errors) != 0 || len(res.Replaced)+len(res.Started) != 0 {
		t.Fatalf("the next agent: %+v", res)
	}

	// Told to stop before it began: the old one is not touched.
	rt = runtime.NewFake()
	rt.AddImage("caddy:2")
	old := seedManaged(rt, "caddy", "caddy:1", true)
	NewReconciler(rt, fast).Pass(ctx, p, PassOptions{})
	if o, ok := rt.Get(old); !ok || !o.Running {
		t.Fatal("a stopped agent began a replacement")
	}
}
