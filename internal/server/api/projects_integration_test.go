//go:build integration

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare/cftest"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

type env struct {
	t     *testing.T
	d     *db.DB
	h     http.Handler
	rel   Releaser
	gone  chan string // previews whose images were freed
	owner string
	agent string
}

func newEnv(t *testing.T, allocatableMB int) *env {
	t.Helper()
	url, _ := testutil.StartPostgres(t)
	ctx := context.Background()
	d, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	owner, _ := d.CreateToken(ctx, "owner")
	agent, _ := d.CreateToken(ctx, "agent")
	e := &env{t: t, d: d, owner: owner, agent: agent, gone: make(chan string, 10)}
	e.h, e.rel = NewServer(Config{Store: d, Model: d, Domains: d, Adopted: d, Ops: d, AllocatableMB: allocatableMB,
		Base: compile.Base{Domain: "zyphron.test", Network: "zyphron", DefaultMemoryMB: 256,
			PublicIP: netip.MustParseAddr("203.0.113.7")},
		PreviewGone: func(_ context.Context, project, service string) { e.gone <- project + "/" + service }})
	return e
}

func (e *env) call(method, path, body string, want int) map[string]any {
	e.t.Helper()
	rec := do(e.t, e.h, method, path, e.owner, body)
	if rec.Code != want {
		e.t.Fatalf("%s %s: %d %s (want %d)", method, path, rec.Code, rec.Body, want)
	}
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func (e *env) plan() plan.Plan {
	e.t.Helper()
	p, err := e.d.LatestPlan(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) setup() {
	e.call("POST", "/v1/projects", `{"name":"demo"}`, http.StatusCreated)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"memory_mb":256,"health_path":"/healthz"}`, http.StatusOK)
}

// A service's volumes are checked when it is set, before any release exists.
func TestServiceMountsCheckedEarly(t *testing.T) {
	e := newEnv(t, 0)
	e.call("POST", "/v1/projects", `{"name":"demo"}`, http.StatusCreated)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"volumes":[{"source":"data","target":"/"}]}`, http.StatusBadRequest)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"volumes":[{"source":"a b","target":"/data"}]}`, http.StatusBadRequest)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"networks":["bad net"]}`, http.StatusBadRequest)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"cron":[{"name":"x","schedule":"61 * * * *","command":["a"]}]}`, http.StatusBadRequest)
	// Zyphron's own networks (its database, BuildKit) are never an app's.
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"networks":["zyphron-db"]}`, http.StatusBadRequest)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"volumes":[{"source":"data","target":"/data"}]}`, http.StatusOK)
}

// env adds variables, env_remove takes them away.
func TestEnvRemove(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	e.call("PUT", "/v1/projects/demo/services/web", `{"env":{"A":"1","B":"2"}}`, http.StatusOK)
	e.call("PUT", "/v1/projects/demo/services/web", `{"env":{"C":"3"},"env_remove":["A"]}`, http.StatusOK)
	snap, err := e.d.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Projects[0].Services[0].Env; len(got) != 2 || got["B"] != "2" || got["C"] != "3" {
		t.Fatalf("env %v", got)
	}
}

func (e *env) promote(rel string) {
	e.t.Helper()
	body := `[{"id":"demo-web-` + rel + `-9","service":"demo-web","release":"` + rel + `","kind":"release.promoted","message":"ok","at":"2026-12-04T10:00:00Z"}]`
	if rec := do(e.t, e.h, "POST", "/v1/agent/events", e.agent, body); rec.Code != http.StatusNoContent {
		e.t.Fatalf("events: %d %s", rec.Code, rec.Body)
	}
}

func TestDeployCreatesReleaseAndPlan(t *testing.T) {
	e := newEnv(t, 4096)
	// An owner-written plan (Phase 0) keeps its containers when services deploy.
	e.call("PUT", "/v1/plan", `{"containers":[{"service":"db","name":"db","image":"postgres:18"}],"routes":[]}`, http.StatusCreated)
	e.setup()
	out := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)
	rel, _ := out["release"].(string)
	if rel == "" || out["revision"] == nil {
		t.Fatalf("deploy reply: %v", out)
	}
	p := e.plan()
	if err := p.Validate(); err != nil {
		t.Fatalf("published plan invalid: %v", err)
	}
	if len(p.Containers) != 1 || p.Containers[0].Service != "db" {
		t.Fatalf("owner containers lost: %+v", p.Containers)
	}
	if len(p.Services) != 1 || p.Services[0].Candidate == nil || p.Services[0].Candidate.ReleaseID != rel ||
		p.Services[0].Candidate.Container.Image != "web:1" {
		t.Fatalf("services: %+v", p.Services)
	}
	if len(p.Routes) != 1 || p.Routes[0].Hosts[0] != "demo.zyphron.test" {
		t.Fatalf("routes: %+v", p.Routes)
	}
	list := do(t, e.h, "GET", "/v1/projects/demo/services/web/releases", e.owner, "")
	if list.Code != 200 || !strings.Contains(list.Body.String(), rel) || !strings.Contains(list.Body.String(), `"releasing"`) {
		t.Fatalf("releases: %d %s", list.Code, list.Body)
	}
	// A plan written by hand cannot carry services: they come from deploys.
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[],"services":[{"project":"x","name":"y","port":1}]}`, http.StatusBadRequest)
	// Re-putting the owner plan keeps the deployed service.
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[]}`, http.StatusCreated)
	if p := e.plan(); len(p.Services) != 1 {
		t.Fatalf("owner plan put dropped services: %+v", p.Services)
	}
	e.call("POST", "/v1/projects/demo/services/api/deploy", `{"image":"api:1"}`, http.StatusNotFound)
	e.call("POST", "/v1/projects/demo/services/web/deploy", `{}`, http.StatusBadRequest)
	e.call("POST", "/v1/projects", `{"name":"demo"}`, http.StatusConflict)
	e.call("POST", "/v1/projects", `{"name":"Bad_Name"}`, http.StatusBadRequest)
}

func TestDeployRefusedOverMemory(t *testing.T) {
	e := newEnv(t, 300)
	e.setup()
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"memory_mb":512}`, http.StatusOK)
	out := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusUnprocessableEntity)
	if msg, _ := out["error"].(string); !strings.Contains(msg, "512") || !strings.Contains(msg, "300") {
		t.Fatalf("refusal: %v", out)
	}
}

func TestSecondDeployWhileReleasingIsRefused(t *testing.T) {
	e := newEnv(t, 4096)
	e.setup()
	first := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)["release"].(string)
	out := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:2"}`, http.StatusConflict)
	if out["release"] != first {
		t.Fatalf("409 should name the release in progress %s: %v", first, out)
	}
	second := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:2","replace":true}`, http.StatusCreated)["release"].(string)
	if st, _ := e.d.ReleaseStatus(context.Background(), first); st != db.StatusSuperseded {
		t.Fatalf("replaced release status %q", st)
	}
	if c := e.plan().Services[0].Candidate; c.ReleaseID != second {
		t.Fatalf("candidate %s, want %s", c.ReleaseID, second)
	}
}

func TestManualActionsBumpRevision(t *testing.T) {
	e := newEnv(t, 4096)
	e.setup()
	e.call("POST", "/v1/projects/demo/services/web/pause", ``, http.StatusConflict) // nothing in progress
	r1 := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)["release"].(string)
	a := e.call("POST", "/v1/projects/demo/services/web/pause", ``, http.StatusOK)["action_revision"].(float64)
	if s := e.plan().Services[0]; s.Action != plan.ActionPause || float64(s.ActionRevision) != a {
		t.Fatalf("plan action %q/%d, want pause/%v", s.Action, s.ActionRevision, a)
	}
	b := e.call("POST", "/v1/projects/demo/services/web/resume", ``, http.StatusOK)["action_revision"].(float64)
	if b <= a || e.plan().Services[0].Action != plan.ActionResume {
		t.Fatalf("resume revision %v after %v", b, a)
	}
	e.call("POST", "/v1/projects/demo/services/web/explode", ``, http.StatusNotFound)

	// The agent's promoted event finishes the release and the plan follows.
	e.promote(r1)
	if s := e.plan().Services[0]; s.Stable == nil || s.Stable.ReleaseID != r1 || s.Candidate != nil {
		t.Fatalf("after promotion: %+v", s)
	}
	ev := do(t, e.h, "GET", "/v1/events?after=0", e.owner, "")
	if ev.Code != 200 || !strings.Contains(ev.Body.String(), "release.promoted") {
		t.Fatalf("events: %d %s", ev.Code, ev.Body)
	}

	// Rollback redeploys a release that served before.
	r2 := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:2"}`, http.StatusCreated)["release"].(string)
	e.promote(r2)
	r3 := e.call("POST", "/v1/projects/demo/services/web/rollback", `{"release":"`+r1+`"}`, http.StatusCreated)["release"].(string)
	if c := e.plan().Services[0].Candidate; c == nil || c.ReleaseID != r3 || c.Container.Image != "web:1" {
		t.Fatalf("rollback candidate: %+v", c)
	}
	e.call("POST", "/v1/projects/demo/services/web/rollback", `{"release":"rnope"}`, http.StatusNotFound)
}

func TestServiceChangeKeepsUnsetFieldsAndIsAdmitted(t *testing.T) {
	e := newEnv(t, 600)
	e.setup() // port 8080, 256 MB, /healthz
	e.call("PUT", "/v1/projects/demo/services/web", `{"env":{"A":"1"},"release_command":["migrate"]}`, http.StatusOK)
	e.call("PUT", "/v1/projects/demo/services/web", `{"replicas":2}`, http.StatusOK)
	web := func() compile.Service {
		snap, err := e.d.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return snap.Projects[0].Services[0]
	}
	if s := web(); s.Port != 8080 || s.MemoryMB != 256 || s.HealthPath != "/healthz" || s.Env["A"] != "1" ||
		len(s.ReleaseCommand) != 1 || s.Replicas != 2 {
		t.Fatalf("a partial change reset other fields: %+v", s)
	}
	out := e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)
	e.promote(out["release"].(string))
	// Replicas apply to the running version now, so they pass admission: 3 x 256 > 600.
	refusal := e.call("PUT", "/v1/projects/demo/services/web", `{"replicas":3}`, http.StatusUnprocessableEntity)
	if msg, _ := refusal["error"].(string); !strings.Contains(msg, "600") {
		t.Fatalf("refusal: %v", refusal)
	}
	if s := web(); s.Replicas != 2 {
		t.Fatalf("refused change applied: replicas %d", s.Replicas)
	}
}

// A pipeline's release goes through the same checks as a deploy and is
// published to the agent; a newer one replaces a release in progress.
func TestPipelineReleaseIsPublished(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	first, err := e.rel.CreateRelease(ctx, "demo", "web", "127.0.0.1:5000/demo/web@sha256:aa", "")
	if err != nil {
		t.Fatal(err)
	}
	if c := e.plan().Services[0].Candidate; c == nil || c.ReleaseID != first || c.Container.Image != "127.0.0.1:5000/demo/web@sha256:aa" {
		t.Fatalf("plan candidate %+v", c)
	}
	second, err := e.rel.CreateRelease(ctx, "demo", "web", "127.0.0.1:5000/demo/web@sha256:bb", "")
	if err != nil || second == first {
		t.Fatalf("second release %q, %v", second, err)
	}
	if c := e.plan().Services[0].Candidate; c.ReleaseID != second {
		t.Fatalf("candidate %s, want the newer %s", c.ReleaseID, second)
	}
	if _, err := e.rel.CreateRelease(ctx, "demo", "nope", "x", ""); !errors.Is(err, compile.ErrNotFound) {
		t.Fatalf("unknown service: %v", err)
	}
}

func TestPreviewLifecycle(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	prodRel, err := e.rel.CreateRelease(ctx, "demo", "web", "127.0.0.1:5000/demo/web@sha256:prod", "")
	if err != nil {
		t.Fatal(err)
	}
	e.promote(prodRel)
	e.call("PUT", "/v1/projects/demo/services/pr1-x", `{"port":8080}`, http.StatusBadRequest) // kept for previews
	// Production secrets stay in production: a pull request runs whoever-wrote-it's code.
	e.call("PUT", "/v1/projects/demo/services/web", `{"env":{"DATABASE_URL":"postgres://prod","MODE":"prod"}}`, http.StatusOK)
	// Production data stays in production too: a preview gets the command, never the volumes.
	e.call("PUT", "/v1/projects/demo/services/web", `{"volumes":[{"source":"demo-data","target":"/data"}],"command":["web","--serve"],"networks":["legacy_default"],
		"cron":[{"name":"cleanup","schedule":"@hourly","command":["web","cleanup"]}]}`, http.StatusOK)
	e.call("PUT", "/v1/projects/demo/services/web", `{"volumes":[{"source":"demo-data","target":"/"}]}`, http.StatusBadRequest)
	for _, s := range e.plan().Services {
		if s.ID() == "demo-web" && (len(s.Stable.Container.Volumes) != 1 || len(s.Stable.Container.Command) != 2 ||
			len(s.Stable.Container.Networks) != 2 || len(s.Cron) != 1) {
			t.Fatalf("production service %+v", s.Stable.Container)
		}
	}

	pr := func(n int) pipeline.Request {
		return pipeline.Request{Project: "demo", Service: "web", PR: n, Branch: fmt.Sprintf("pr-%d", n)}
	}
	url, _, err := e.rel.Preview(ctx, pr(1), "127.0.0.1:5000/demo/pr1-web@sha256:1", map[string]string{"MODE": "preview"})
	if err != nil || url != "https://pr-1-demo.zyphron.test" {
		t.Fatalf("preview: %q, %v", url, err)
	}
	p := e.plan()
	var pv *plan.Service
	for i := range p.Services {
		if p.Services[i].ID() == "demo-pr1-web" {
			pv = &p.Services[i]
		}
	}
	if pv == nil || pv.Candidate == nil || pv.Candidate.Container.MemoryMB != 256 || pv.Candidate.Container.Env["MODE"] != "preview" ||
		pv.Candidate.Container.Env["DATABASE_URL"] != "" || pv.Strategy != plan.StrategyBlueGreen ||
		len(pv.Candidate.Container.Volumes) != 0 || len(pv.Candidate.Container.Command) != 2 || len(pv.Candidate.Container.Networks) != 1 ||
		len(pv.Cron) != 0 {
		t.Fatalf("preview service %+v", pv)
	}
	for n := 2; n <= 4; n++ {
		if _, _, err := e.rel.Preview(ctx, pr(n), fmt.Sprintf("127.0.0.1:5000/demo/pr%d-web@sha256:%d", n, n), nil); err != nil {
			t.Fatal(err)
		}
	}
	ids := map[string]bool{}
	for _, s := range e.plan().Services {
		ids[s.ID()] = true
	}
	if ids["demo-pr1-web"] || !ids["demo-pr2-web"] || !ids["demo-pr4-web"] || !ids["demo-web"] {
		t.Fatalf("after a 4th preview: %v", ids)
	}
	evs, _ := e.d.EventsAfter(ctx, 0, 100)
	evicted := false
	for _, ev := range evs {
		evicted = evicted || (ev.Kind == "preview.evicted" && ev.Service == "demo-pr1-web")
	}
	if !evicted {
		t.Fatalf("no eviction event in %+v", evs)
	}

	e.rel.ClosePR(ctx, github.Link{Project: "demo", Service: "web"}, 3)
	e.rel.ClosePR(ctx, github.Link{Project: "demo", Service: "web"}, 99) // no preview: nothing happens
	for _, s := range e.plan().Services {
		if s.ID() == "demo-pr3-web" {
			t.Fatal("closed pull request's preview still in the plan")
		}
	}
	if s := e.plan().Services[0]; s.ID() != "demo-web" || s.Stable == nil || s.Stable.ReleaseID != prodRel || s.Candidate != nil {
		t.Fatalf("production changed: %+v", s)
	}
}

func TestPRClosedTearsDown(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	if _, _, err := e.rel.Preview(ctx, pipeline.Request{Project: "demo", Service: "web", PR: 7}, "127.0.0.1:5000/demo/pr7-web@sha256:7", nil); err != nil {
		t.Fatal(err)
	}
	if len(e.plan().Routes) != 1 || e.plan().Routes[0].Hosts[0] != "pr-7-demo.zyphron.test" {
		t.Fatalf("routes %+v", e.plan().Routes)
	}
	e.rel.ClosePR(ctx, github.Link{Project: "demo", Service: "web"}, 7)
	if p := e.plan(); len(p.Services) != 0 || len(p.Routes) != 0 {
		t.Fatalf("after close: %+v", p)
	}
	select {
	case got := <-e.gone:
		if got != "demo/pr7-web" {
			t.Fatalf("freed %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the preview's images were not freed")
	}
	evs, _ := e.d.EventsAfter(ctx, 0, 100)
	if len(evs) == 0 || evs[len(evs)-1].Kind != "preview.closed" || !strings.Contains(evs[len(evs)-1].Message, "#7") {
		t.Fatalf("feed %+v", evs)
	}
}

// A pull request closed while its run builds: the run is cancelled, a late
// Preview call with that run's (cancelled) context deploys nothing, and the
// pull request's images are freed even though no preview service existed.
func TestPRClosedDuringItsRun(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	runs := &fakeRuns{}
	e.rel.s.runs = runs
	runCtx, cancel := context.WithCancel(ctx)
	runs.onCancelPR = cancel
	e.rel.ClosePR(ctx, github.Link{Project: "demo", Service: "web"}, 3)
	if runs.cancelledPR != "demo/web#3" {
		t.Fatalf("cancelled %q", runs.cancelledPR)
	}
	select {
	case got := <-e.gone:
		if got != "demo/pr3-web" {
			t.Fatalf("freed %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the pull request's images were not freed")
	}
	if _, _, err := e.rel.Preview(runCtx, pipeline.Request{Project: "demo", Service: "web", PR: 3}, "127.0.0.1:5000/demo/pr3-web@sha256:3", nil); err == nil {
		t.Fatal("a cancelled run deployed a preview")
	}
	if p := e.plan(); len(p.Services) != 0 {
		t.Fatalf("preview deployed after close: %+v", p.Services)
	}
}

func TestDomainAPI(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	got := e.call("POST", "/v1/projects/demo/domains", `{"host":"Shop.Example.COM."}`, http.StatusCreated)
	rec, _ := got["record"].(map[string]any)
	if got["host"] != "shop.example.com" || got["status"] != "pending" || rec["type"] != "CNAME" || rec["value"] != "demo.zyphron.test" {
		t.Fatalf("add: %v", got)
	}
	got = e.call("POST", "/v1/projects/demo/domains", `{"host":"example.org","service":"web"}`, http.StatusCreated)
	if rec, _ := got["record"].(map[string]any); rec["type"] != "A" || rec["value"] != "203.0.113.7" {
		t.Fatalf("apex record: %v", got)
	}
	// Names under the base domain are Zyphron's own; IPs and wildcards are not domains.
	for _, bad := range []string{"x.zyphron.test", "203.0.113.7", "*.example.com", "localhost"} {
		e.call("POST", "/v1/projects/demo/domains", `{"host":"`+bad+`"}`, http.StatusBadRequest)
	}
	e.call("POST", "/v1/projects/demo/domains", `{"host":"shop.example.com"}`, http.StatusConflict)
	e.call("POST", "/v1/projects/nope/domains", `{"host":"a.example.com"}`, http.StatusNotFound)
	// The old unverified hosts setting is gone, with a pointer.
	if rec := do(t, e.h, "PUT", "/v1/projects/demo/services/web", e.owner, `{"hosts":["x.example.com"]}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "domains add") {
		t.Fatalf("hosts: %d %s", rec.Code, rec.Body)
	}
	rr := do(t, e.h, "GET", "/v1/projects/demo/domains", e.owner, "")
	var list []map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list) != 2 {
		t.Fatalf("list: %s", rr.Body)
	}
	// A verified domain is routed; removing it unroutes it at once.
	prod, _ := e.rel.CreateRelease(ctx, "demo", "web", "web:1", "")
	e.promote(prod)
	if err := e.d.SetDomainStatus(ctx, "shop.example.com", "verified", "ok", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.rel.Republish(ctx); err != nil {
		t.Fatal(err)
	}
	if r := e.plan().Routes; len(r) != 1 || !slices.Contains(r[0].Hosts, "shop.example.com") {
		t.Fatalf("verified domain not routed: %+v", r)
	}
	e.call("DELETE", "/v1/projects/demo/domains/example.org", "", http.StatusNoContent)
	if r := e.plan().Routes; len(r) != 1 || !slices.Contains(r[0].Hosts, "shop.example.com") || slices.Contains(r[0].Hosts, "example.org") {
		t.Fatalf("routes %+v", r)
	}
	e.call("DELETE", "/v1/projects/demo/domains/shop.example.com", "", http.StatusNoContent)
	if r := e.plan().Routes; len(r) != 1 || slices.Contains(r[0].Hosts, "shop.example.com") {
		t.Fatalf("routes after remove %+v", r)
	}
	e.call("DELETE", "/v1/projects/demo/domains/shop.example.com", "", http.StatusNotFound)
}

// plainBox stands in for the master key.
type plainBox struct{}

func (plainBox) Seal(b []byte) ([]byte, error) { return append([]byte("sealed:"), b...), nil }
func (plainBox) Open(b []byte) ([]byte, error) { return bytes.TrimPrefix(b, []byte("sealed:")), nil }

const cfToken = "cf-token-0123456789-0123456789-012345"

func (e *env) withCloudflare() *cftest.API {
	api := cftest.New(e.t, cfToken, "zyphron.test", "example.com")
	base := compile.Base{Domain: "zyphron.test", Network: "zyphron", DefaultMemoryMB: 256, PublicIP: netip.MustParseAddr("203.0.113.7")}
	e.h, e.rel = NewServer(Config{Store: e.d, Model: e.d, Domains: e.d, Adopted: e.d, Ops: e.d, Base: base,
		DNS: &dnsconn.Conn{Secrets: e.d, Box: plainBox{}, Base: base, API: api.URL}})
	return api
}

func TestCloudflareAPI(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	if rec := do(t, e.h, "PUT", "/v1/projects/demo/cloudflare", e.owner, `{"proxied":true}`); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "cloudflare connect") {
		t.Fatalf("not connected: %d %s", rec.Code, rec.Body)
	}
	cf := e.withCloudflare()
	if e.plan().DNS != nil {
		t.Fatal("the plan names a DNS provider before one was connected")
	}
	if got := e.call("PUT", "/v1/cloudflare", `{"token":"`+strings.ToUpper(cfToken)+`"}`, http.StatusUnprocessableEntity); got["error"] == "" {
		t.Fatal("a wrong token without a reason")
	}
	got := e.call("PUT", "/v1/cloudflare", `{"token":"`+cfToken+`"}`, http.StatusOK)
	if got["connected"] != true || got["wildcard_ok"] != true || cf.At("*.zyphron.test") != "A 203.0.113.7" {
		t.Fatalf("connected %v, records %v", got, cf.At("*.zyphron.test"))
	}
	// The plan names the connection, never the token; only the agent may ask for it.
	p := e.plan()
	if b, _ := json.Marshal(p); p.DNS == nil || p.DNS.Domain != "zyphron.test" || strings.Contains(string(b), cfToken) {
		t.Fatalf("plan DNS %+v", p.DNS)
	}
	if rec := do(t, e.h, "GET", "/v1/agent/dns", e.owner, ""); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("the owner's token reads the provider's secret: %d", rec.Code)
	}
	if rec := do(t, e.h, "GET", "/v1/agent/dns", e.agent, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), cfToken) {
		t.Fatalf("agent: %d %s", rec.Code, rec.Body)
	}

	// Custom domains get their record; a record somebody else made stays.
	if got := e.call("POST", "/v1/projects/demo/domains", `{"host":"shop.example.com"}`, http.StatusCreated); got["record_made"] != true {
		t.Fatalf("domain %v", got)
	}
	cf.Put("example.com", cloudflare.Record{Type: "A", Name: "old.example.com", Content: "198.51.100.9"})
	if got := e.call("POST", "/v1/projects/demo/domains", `{"host":"old.example.com"}`, http.StatusCreated); got["record_made"] == true ||
		!strings.Contains(fmt.Sprint(got["note"]), "198.51.100.9") || cf.At("old.example.com") != "A 198.51.100.9" {
		t.Fatalf("a record of somebody else: %v, now %s", got, cf.At("old.example.com"))
	}
	e.call("DELETE", "/v1/projects/demo/domains/old.example.com", "", http.StatusNoContent)
	if cf.At("old.example.com") == "" {
		t.Fatal("removing the domain removed a record Zyphron did not make")
	}

	// The proxy switch: the project's own name gets a record while proxied.
	prod, _ := e.rel.CreateRelease(ctx, "demo", "web", "web:1", "")
	e.promote(prod)
	got = e.call("PUT", "/v1/projects/demo/cloudflare", `{"proxied":true}`, http.StatusOK)
	if changed, _ := got["changed"].([]any); got["proxied"] != true || len(changed) != 2 || !cf.Proxied("shop.example.com") || !cf.Proxied("demo.zyphron.test") {
		t.Fatalf("response %v", got)
	}
	if r := e.plan().Routes; len(r) != 1 || !r[0].Cloudflare {
		t.Fatalf("routes %+v", r)
	}
	// Cloudflare refusing changes nothing.
	cf.Refuse("Invalid access token")
	if rec := do(t, e.h, "PUT", "/v1/projects/demo/cloudflare", e.owner, `{"proxied":false}`); rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "Invalid access token") {
		t.Fatalf("cloudflare error: %d %s", rec.Code, rec.Body)
	}
	if on, _ := e.d.CloudflareOn(ctx, "demo"); !on {
		t.Fatal("switch changed although Cloudflare refused")
	}
	cf.Refuse("")
	e.call("PUT", "/v1/projects/demo/cloudflare", `{"proxied":false}`, http.StatusOK)
	if cf.At("demo.zyphron.test") != "" || cf.Proxied("shop.example.com") {
		t.Fatal("unproxied names keep their proxied records")
	}
	e.call("PUT", "/v1/projects/nope/cloudflare", `{"proxied":true}`, http.StatusNotFound)

	// Deleting the project takes the records Zyphron made with it.
	e.call("DELETE", "/v1/projects/demo", "", http.StatusOK)
	if cf.At("shop.example.com") != "" {
		t.Fatal("the deleted project's record is still there")
	}
	// Disconnecting keeps the wildcard record: sites use it.
	e.call("DELETE", "/v1/cloudflare", "", http.StatusNoContent)
	if d := e.plan().DNS; d == nil || d.Domain != "" || cf.At("*.zyphron.test") == "" {
		t.Fatalf("after disconnecting: plan %+v, wildcard %q", d, cf.At("*.zyphron.test"))
	}
	e.call("DELETE", "/v1/cloudflare", "", http.StatusConflict)
}

// An address is a project's own, checked against everything that answers under
// the base domain, and can change later.
func TestAddresses(t *testing.T) {
	e := newEnv(t, 0)
	cf := e.withCloudflare()
	e.call("PUT", "/v1/cloudflare", `{"token":"`+cfToken+`"}`, http.StatusOK)
	cf.Put("zyphron.test", cloudflare.Record{Type: "A", Name: "live.zyphron.test", Content: "198.51.100.9"})

	if got := e.call("GET", "/v1/addresses?for=acme/My_Shop.git", "", http.StatusOK); got["subdomain"] != "my-shop" || got["free"] != true {
		t.Fatalf("suggestion %v", got)
	}
	if got := e.call("POST", "/v1/projects", `{"name":"shop","subdomain":"my-shop"}`, http.StatusCreated); got["host"] != "my-shop.zyphron.test" {
		t.Fatalf("created %v", got)
	}
	if got := e.call("GET", "/v1/addresses?for=acme/my-shop", "", http.StatusOK); got["subdomain"] != "my-shop-2" {
		t.Fatalf("suggestion for a taken name %v", got)
	}
	for name, want := range map[string]string{"my-shop": "shop", "live": "outside Zyphron", "pr-4-x": "previews", "No": "lowercase"} {
		if got := e.call("GET", "/v1/addresses?name="+name, "", http.StatusOK); got["free"] == true || !strings.Contains(fmt.Sprint(got["why"]), want) {
			t.Fatalf("%s: %v, want why with %q", name, got, want)
		}
	}
	e.call("POST", "/v1/projects", `{"name":"my-shop"}`, http.StatusConflict)
	e.call("POST", "/v1/projects", `{"name":"live"}`, http.StatusConflict)
	e.call("POST", "/v1/projects", `{"name":"live","take":true}`, http.StatusCreated)

	e.call("PUT", "/v1/projects/shop/services/web", `{"port":8080}`, http.StatusOK)
	prod, err := e.rel.CreateRelease(context.Background(), "shop", "web", "web:1", "")
	if err != nil {
		t.Fatal(err)
	}
	e.promote(prod)
	if h := e.plan().Routes[0].Hosts; !slices.Equal(h, []string{"my-shop.zyphron.test"}) {
		t.Fatalf("hosts %v", h)
	}
	e.call("PUT", "/v1/projects/shop/address", `{"subdomain":"live"}`, http.StatusConflict)
	e.call("PUT", "/v1/projects/shop/address", `{"subdomain":"store"}`, http.StatusOK)
	if h := e.plan().Routes[0].Hosts; !slices.Equal(h, []string{"store.zyphron.test"}) {
		t.Fatalf("hosts after the change %v", h)
	}
	e.call("POST", "/v1/projects", `{"name":"my-shop"}`, http.StatusCreated) // free again
	e.call("PUT", "/v1/projects/nope/address", `{"subdomain":"x"}`, http.StatusNotFound)
}

// The agent's OOM rule asks the server for a raise: the server checks the
// ceiling and the memory it may hand out, then changes the model and plan.
func TestAgentRaisesMemory(t *testing.T) {
	e := newEnv(t, 2048)
	e.setup() // web: 256 MB
	ctx := context.Background()
	rel, _ := e.rel.CreateRelease(ctx, "demo", "web", "web:1", "")
	e.promote(rel)
	raise := func(body string, want int) {
		t.Helper()
		if rec := do(t, e.h, "POST", "/v1/agent/resources", e.agent, body); rec.Code != want {
			t.Fatalf("%s: %d %s (want %d)", body, rec.Code, rec.Body, want)
		}
	}
	raise(`{"service":"demo-web","memory_mb":384,"why":"OOM-killed 3 times in 30m0s at 256 MB"}`, http.StatusOK)
	p := e.plan()
	if m := p.Services[0].Stable.Container.MemoryMB; m != 384 {
		t.Fatalf("plan memory %d", m)
	}
	evs, err := e.d.EventsAfter(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evs {
		found = found || (ev.Kind == "resource.raised" && strings.Contains(ev.Message, "384 MB"))
	}
	if !found {
		t.Fatalf("no resource.raised event in %+v", evs)
	}
	raise(`{"service":"demo-web","memory_mb":1088}`, http.StatusConflict)  // a second raise within the hour
	raise(`{"service":"demo-web","memory_mb":256}`, http.StatusBadRequest) // not a raise
	raise(`{"service":"demo-nope","memory_mb":512}`, http.StatusNotFound)
	if rec := do(t, e.h, "POST", "/v1/agent/resources", e.owner, `{"service":"demo-web","memory_mb":512}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("owner token: %d", rec.Code)
	}

	small := newEnv(t, 400)
	small.setup()
	rel, _ = small.rel.CreateRelease(ctx, "demo", "web", "web:1", "")
	small.promote(rel)
	// The ceiling is capped at allocatable memory: a step past it is granted up to it.
	if rec := do(t, small.h, "POST", "/v1/agent/resources", small.agent, `{"service":"demo-web","memory_mb":512}`); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"memory_mb":400`) {
		t.Fatalf("over allocatable: %d %s", rec.Code, rec.Body)
	}
}

func TestServerProjectSettingsRefused(t *testing.T) {
	e := newEnv(t, 0)
	e.call("POST", "/v1/projects", `{"name":"zyphron"}`, http.StatusCreated)
	if rec := do(t, e.h, "PUT", "/v1/projects/zyphron/services/server", e.owner, `{"port":7800,"strategy":"canary"}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "blue-green") {
		t.Fatalf("canary: %d %s", rec.Code, rec.Body)
	}
	e.call("PUT", "/v1/projects/zyphron/services/server", `{"port":7800,"health_path":"/healthz"}`, http.StatusOK)
}

// A raise past the ceiling is granted up to the ceiling (not refused), and a
// service gets at most one raise an hour, whatever the agent remembers.
func TestRaiseClampedToCeilingAndOncePerHour(t *testing.T) {
	e := newEnv(t, 0)
	e.call("POST", "/v1/projects", `{"name":"demo"}`, http.StatusCreated)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":8080,"memory_mb":960,"max_memory_mb":1024}`, http.StatusOK)
	ctx := context.Background()
	rel, _ := e.rel.CreateRelease(ctx, "demo", "web", "web:1", "")
	e.promote(rel)
	rec := do(t, e.h, "POST", "/v1/agent/resources", e.agent, `{"service":"demo-web","memory_mb":1472,"why":"OOM"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"memory_mb":1024`) {
		t.Fatalf("raise past the ceiling: %d %s", rec.Code, rec.Body)
	}
	if m := e.plan().Services[0].Stable.Container.MemoryMB; m != 1024 {
		t.Fatalf("plan memory %d", m)
	}
	// At the ceiling: nothing to grant.
	e.call("PUT", "/v1/projects/demo/services/web", `{"max_memory_mb":2048}`, http.StatusOK)
	rec = do(t, e.h, "POST", "/v1/agent/resources", e.agent, `{"service":"demo-web","memory_mb":1536,"why":"OOM"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "hour") {
		t.Fatalf("second raise within the hour: %d %s", rec.Code, rec.Body)
	}
}

// Two services cannot be given the same generated host, and names shaped
// like a preview's host are kept for pull requests.
func TestHostClashesRefused(t *testing.T) {
	e := newEnv(t, 0)
	ctx := context.Background()
	e.call("POST", "/v1/projects", `{"name":"x"}`, http.StatusCreated)
	e.call("PUT", "/v1/projects/x/services/web", `{"port":8080}`, http.StatusOK)
	e.call("PUT", "/v1/projects/x/services/api", `{"port":8080}`, http.StatusOK)
	for _, svc := range []string{"web", "api"} {
		rel, _ := e.rel.CreateRelease(ctx, "x", svc, svc+":1", "")
		body := `[{"id":"x-` + svc + `-` + rel + `","service":"x-` + svc + `","release":"` + rel + `","kind":"release.promoted","message":"ok","at":"2026-12-04T10:00:00Z"}]`
		if rec := do(t, e.h, "POST", "/v1/agent/events", e.agent, body); rec.Code != http.StatusNoContent {
			t.Fatalf("events: %d %s", rec.Code, rec.Body)
		}
	}
	// x's api answers at api-x.<base>: no project gets that address, and one that
	// had it before x's service came cannot serve there.
	e.call("POST", "/v1/projects", `{"name":"api-x"}`, http.StatusConflict)
	if err := e.d.CreateProject(ctx, "api-x"); err != nil {
		t.Fatal(err)
	}
	rec := do(t, e.h, "PUT", "/v1/projects/api-x/services/web", e.owner, `{"port":8080}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "api-x.") {
		t.Fatalf("clashing service: %d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{"/v1/projects/x/services/pr-3", "/v1/projects/x/services/pr-3-api"} {
		if rec := do(t, e.h, "PUT", path, e.owner, `{"port":8080}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := do(t, e.h, "POST", "/v1/projects", e.owner, `{"name":"pr-3-x"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("project pr-3-x: %d %s", rec.Code, rec.Body)
	}
}

func TestMetricsAPI(t *testing.T) {
	e := newEnv(t, 0)
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute).Format(time.RFC3339)
	post := func(body string) int {
		return do(t, e.h, "POST", "/v1/agent/metrics", e.agent, body).Code
	}
	if c := post(`[{"at":"` + at + `","subject":"s/shop-web","cpu":0.5,"requests":2,"errors":1,"latency":[0,0,0,0,0,0,0,2]}]`); c != http.StatusNoContent {
		t.Fatalf("store: %d", c)
	}
	for _, bad := range []string{`[{"at":"` + at + `","subject":"x"}]`, `[{"at":"2099-01-01T00:00:00Z","subject":"host"}]`, `{}`} {
		if c := post(bad); c != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, c)
		}
	}
	got := e.call("GET", "/v1/metrics?of=shop/web&last=1h", "", http.StatusOK)
	ps, _ := got["points"].([]any)
	if len(ps) != 1 || got["step_s"] != 60.0 {
		t.Fatalf("%v", got)
	}
	if p := ps[0].(map[string]any); p["cpu"] != 0.5 || p["p95_ms"].(float64) < 8 || p["p95_ms"].(float64) > 11.4 || p["latency"] != nil {
		t.Fatalf("%v", p)
	}
	for _, q := range []string{"of=nonsense", "last=5s", "last=400d", "last=x"} {
		e.call("GET", "/v1/metrics?"+q, "", http.StatusBadRequest)
	}
	if rec := do(t, e.h, "GET", "/v1/usage", e.owner, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "s/shop-web") {
		t.Fatalf("usage: %d %s", rec.Code, rec.Body)
	}
}

// The server's own address is in the plan from its first start, before there is
// any project; no project may take it.
func TestDashboardAddress(t *testing.T) {
	e := newEnv(t, 0)
	ctx := context.Background()
	base := compile.Base{Domain: "zyphron.test", Dashboard: "ops.zyphron.test", Network: "zyphron", DefaultMemoryMB: 256}
	e.h, e.rel = NewServer(Config{Store: e.d, Model: e.d, Domains: e.d, Adopted: e.d, Ops: e.d, Base: base})
	for range 2 {
		if err := e.rel.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	p := e.plan()
	if p.Dashboard == nil || *p.Dashboard != (plan.Dashboard{Host: "ops.zyphron.test"}) || p.Revision != 1 {
		t.Fatalf("revision %d, dashboard %+v", p.Revision, p.Dashboard)
	}
	e.call("POST", "/v1/projects", `{"name":"ops"}`, http.StatusConflict)
	e.call("POST", "/v1/projects", `{"name":"shop"}`, http.StatusCreated)
	if p := e.plan(); p.Dashboard == nil {
		t.Fatal("lost with the next change")
	}
	rev := e.plan().Revision

	// Kept private from the next start on.
	base.Dashboard = ""
	_, e.rel = NewServer(Config{Store: e.d, Model: e.d, Domains: e.d, Adopted: e.d, Ops: e.d, Base: base})
	if err := e.rel.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if p := e.plan(); p.Dashboard != nil || p.Revision != rev+1 {
		t.Fatalf("revision %d (was %d), dashboard %+v", p.Revision, rev, p.Dashboard)
	}
}

// Behind Cloudflare every name of the project is, a new service's too; a record
// that still serves the site from elsewhere stays as it is.
func TestCloudflareCoversEveryName(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	cf := e.withCloudflare()
	e.call("PUT", "/v1/cloudflare", `{"token":"`+cfToken+`"}`, http.StatusOK)
	ship := func(service string) {
		t.Helper()
		id, err := e.rel.CreateRelease(ctx, "demo", service, service+":1", "")
		if err != nil {
			t.Fatal(err)
		}
		e.promote(id)
	}
	ship("web")
	e.call("PUT", "/v1/projects/demo/services/api", `{"port":8080,"memory_mb":128}`, http.StatusOK)
	ship("api")
	cf.Put("example.com", cloudflare.Record{Type: "A", Name: "old.example.com", Content: "198.51.100.9"})
	e.call("POST", "/v1/projects/demo/domains", `{"host":"OLD.example.com."}`, http.StatusCreated)
	got := e.call("PUT", "/v1/projects/demo/cloudflare", `{"proxied":true}`, http.StatusOK)
	if !cf.Proxied("demo.zyphron.test") || !cf.Proxied("api-demo.zyphron.test") || cf.Proxied("old.example.com") ||
		!strings.Contains(fmt.Sprint(got["skipped"]), "198.51.100.9") {
		t.Fatalf("%v", got)
	}
	e.call("PUT", "/v1/projects/demo/services/docs", `{"port":8080,"memory_mb":128}`, http.StatusOK)
	ship("docs")
	e.rel.s.syncRecords(ctx, false)
	if !cf.Proxied("docs-demo.zyphron.test") {
		t.Fatal("a new service's name is not behind Cloudflare")
	}
	e.call("DELETE", "/v1/projects/demo/services/api", "", http.StatusOK)
	if cf.At("api-demo.zyphron.test") != "" || !cf.Proxied("demo.zyphron.test") {
		t.Fatal("records after a service was deleted")
	}
	e.call("DELETE", "/v1/projects/demo/domains/OLD.example.com.", "", http.StatusNoContent)
	if e.call("PUT", "/v1/projects/demo/cloudflare", `{"proxied":false}`, http.StatusOK); cf.At("demo.zyphron.test") != "" || cf.At("docs-demo.zyphron.test") != "" {
		t.Fatal("records after the switch went off")
	}
}

// A route written by hand to a deployed service would be dropped by the next
// publish, so it is refused.
func TestPlanCannotRouteToAService(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	got := e.call("PUT", "/v1/plan", `{"routes":[{"hosts":["a.example.com"],"upstreams":[{"service":"demo-web","port":8080,"weight":1}]}]}`, http.StatusBadRequest)
	if !strings.Contains(fmt.Sprint(got["error"]), "zyphron domains add") {
		t.Fatal(got)
	}
}
