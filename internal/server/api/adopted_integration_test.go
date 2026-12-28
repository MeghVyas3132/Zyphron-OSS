//go:build integration

package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Adopting puts the container in the plan; the agent's first report records
// what it runs, which the next plan carries for drift checks; forgetting
// takes it out of the plan.
func TestAdoptAPI(t *testing.T) {
	e := newEnv(t, 0)
	e.call("POST", "/v1/projects", `{"name":"shop"}`, http.StatusCreated)
	e.call("POST", "/v1/projects/shop/adopted", `{"name":"bad name"}`, http.StatusBadRequest)
	e.call("POST", "/v1/projects/shop/adopted", `{"name":"legacy-db-1","restart":"sometimes"}`, http.StatusBadRequest)
	e.call("POST", "/v1/projects/nope/adopted", `{"name":"legacy-db-1"}`, http.StatusNotFound)
	e.call("POST", "/v1/projects/shop/adopted", `{"name":"legacy-db-1","memory_mb":512,"restart":"unless-stopped"}`, http.StatusCreated)
	e.call("POST", "/v1/projects/shop/adopted", `{"name":"legacy-db-1"}`, http.StatusConflict)
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[],"adopted":[{"name":"x","project":"shop"}]}`, http.StatusBadRequest)
	p := e.plan()
	if len(p.Adopted) != 1 || p.Adopted[0].Name != "legacy-db-1" || p.Adopted[0].Spec != nil || p.Adopted[0].Networks[0] != "zyphron-app-shop" {
		t.Fatalf("plan after adopt %+v", p.Adopted)
	}

	status := `{"revision":` + strconv.FormatInt(p.Revision, 10) + `,"observed_at":"` + time.Now().UTC().Format(time.RFC3339Nano) + `",
		"adopted":{"legacy-db-1":{"id":"abc","compose_project":"legacy","compose_service":"db","spec":{"image_id":"sha256:pg16"}}}}`
	if rec := do(t, e.h, "POST", "/v1/agent/status", e.agent, status); rec.Code != http.StatusNoContent {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	p2 := e.plan()
	if p2.Revision == p.Revision || len(p2.Adopted) != 1 || p2.Adopted[0].Spec == nil || p2.Adopted[0].Spec.ImageID != "sha256:pg16" ||
		p2.Adopted[0].ID != "abc" || p2.Adopted[0].ComposeProject != "legacy" {
		t.Fatalf("plan after the first report %+v", p2.Adopted)
	}
	// A later report (say, after drift) records nothing and publishes nothing.
	if rec := do(t, e.h, "POST", "/v1/agent/status", e.agent, status); rec.Code != http.StatusNoContent {
		t.Fatalf("status %d", rec.Code)
	}
	if e.plan().Revision != p2.Revision {
		t.Fatal("a repeated report published a plan")
	}

	// The owner routes an existing hostname to it (migration step 3).
	route := `{"containers":[],"routes":[{"hosts":["files.example.com"],"upstreams":[{"service":"%s","port":9000,"weight":1}]}]}`
	e.call("PUT", "/v1/plan", fmt.Sprintf(route, "legacy-db-1"), http.StatusCreated)
	if p := e.plan(); len(p.Routes) != 1 || p.Routes[0].Upstreams[0].Service != "legacy-db-1" || len(p.Adopted) != 1 {
		t.Fatalf("routed plan %+v", p)
	}
	e.call("PUT", "/v1/plan", fmt.Sprintf(route, "nobody"), http.StatusBadRequest)
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[]}`, http.StatusCreated)

	list := e.call("GET", "/v1/projects/shop/adopted", "", http.StatusOK)
	if items, _ := list["adopted"].([]any); len(items) != 1 {
		t.Fatalf("list %v", list)
	}
	e.call("DELETE", "/v1/projects/shop/adopted/legacy-db-1", "", http.StatusNoContent)
	e.call("DELETE", "/v1/projects/shop/adopted/legacy-db-1", "", http.StatusNotFound)
	if p := e.plan(); len(p.Adopted) != 0 {
		t.Fatalf("plan after forget %+v", p.Adopted)
	}
}

// Header rules and redirects reach the plan at once, are replaced as a whole,
// survive other settings changing, and null removes them.
func TestServiceHTTPRulesAPI(t *testing.T) {
	e := newEnv(t, 0)
	e.call("POST", "/v1/projects", `{"name":"shop"}`, http.StatusCreated)
	const svc = "/v1/projects/shop/services/web"
	e.call("PUT", svc, `{"port":8080,"http":{"request_headers":{"X-A":"1"}}}`, http.StatusOK)
	e.call("POST", svc+"/deploy", `{"image":"shop/web:1"}`, http.StatusCreated)
	e.call("PUT", svc, `{"http":{"response_headers":{"X-B":"2"},"redirects":[{"from":"/a","to":"/b"}]}}`, http.StatusOK)
	e.call("PUT", svc, `{"replicas":1}`, http.StatusOK)
	if r := e.plan().Routes; len(r) != 1 || r[0].HTTP == nil || r[0].HTTP.RequestHeaders != nil ||
		r[0].HTTP.ResponseHeaders["X-B"] != "2" || len(r[0].HTTP.Redirects) != 1 {
		t.Fatalf("routes %+v", r)
	}
	e.call("PUT", svc, `{"http":{"redirects":[{"from":"/a","to":"//evil.example"}]}}`, http.StatusBadRequest)
	e.call("PUT", svc, `{"http":null}`, http.StatusOK)
	if r := e.plan().Routes; r[0].HTTP != nil {
		t.Fatalf("not removed: %+v", r[0].HTTP)
	}
}

// Moving a site: its hostname is in the owner's plan (the old container) and
// becomes a project's domain. Caddy takes the first route that matches, so the
// project's comes first; the owner's stays below it, and is the way back.
func TestDomainTakesOverTheOwnersRoute(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	ctx := context.Background()
	e.call("POST", "/v1/projects/demo/adopted", `{"name":"old-web-1"}`, http.StatusCreated)
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[{"hosts":["shop.example.com","other.example.com"],"upstreams":[{"service":"old-web-1","port":80,"weight":1}]}]}`, http.StatusCreated)
	first := func() string {
		t.Helper()
		for _, r := range e.plan().Routes {
			if slices.Contains(r.Hosts, "shop.example.com") {
				return r.Upstreams[0].Service
			}
		}
		t.Fatal("not routed")
		return ""
	}
	rel, _ := e.rel.CreateRelease(ctx, "demo", "web", "web:1", "")
	e.promote(rel)
	e.call("POST", "/v1/projects/demo/domains", `{"host":"shop.example.com"}`, http.StatusCreated)
	if got := first(); got != "old-web-1" {
		t.Fatalf("before the domain is verified: %s", got)
	}
	if err := e.d.SetDomainStatus(ctx, "shop.example.com", "verified", "ok", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.rel.Republish(ctx); err != nil {
		t.Fatal(err)
	}
	if got := first(); got == "old-web-1" {
		t.Fatal("the verified domain still goes to the old container")
	}
	e.call("DELETE", "/v1/projects/demo/domains/shop.example.com", "", http.StatusNoContent)
	if got := first(); got != "old-web-1" {
		t.Fatalf("after the undo: %s", got)
	}
}

// The same for a name under the base domain, which is a project's address.
func TestAddressTakesOverTheOwnersRoute(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	e.call("POST", "/v1/projects/demo/adopted", `{"name":"old-web-1"}`, http.StatusCreated)
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[{"hosts":["old.zyphron.test"],"upstreams":[{"service":"old-web-1","port":80,"weight":1}]}]}`, http.StatusCreated)
	rel, _ := e.rel.CreateRelease(context.Background(), "demo", "web", "web:1", "")
	e.promote(rel)
	first := func() string {
		t.Helper()
		rs := e.plan().Routes
		return rs[slices.IndexFunc(rs, func(r plan.Route) bool { return slices.Contains(r.Hosts, "old.zyphron.test") })].Upstreams[0].Service
	}
	e.call("PUT", "/v1/projects/demo/address", `{"subdomain":"old"}`, http.StatusConflict) // not by accident
	e.call("PUT", "/v1/projects/demo/address", `{"subdomain":"old","take":true}`, http.StatusOK)
	if got := first(); got != "demo-web" {
		t.Fatalf("still served by %s", got)
	}
	e.call("PUT", "/v1/projects/demo/address", `{"subdomain":"demo"}`, http.StatusOK)
	if got := first(); got != "old-web-1" {
		t.Fatalf("after the undo: %s", got)
	}
}

// Forgetting a container the owner's plan routes to would leave a plan that
// cannot be published, and with it every later deploy: it is refused whole.
func TestForgetRefusedWhileRouted(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	e.call("POST", "/v1/projects/demo/adopted", `{"name":"old-web-1"}`, http.StatusCreated)
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[{"hosts":["shop.example.com"],"upstreams":[{"service":"old-web-1","port":80,"weight":1}]}]}`, http.StatusCreated)
	e.call("DELETE", "/v1/projects/demo/adopted/old-web-1", "", http.StatusBadRequest)
	if got := e.plan().Adopted; len(got) != 1 {
		t.Fatalf("refused, yet the plan's adopted containers are %v", got)
	}
	if err := e.rel.Republish(context.Background()); err != nil {
		t.Fatalf("no plan can be published any more: %v", err)
	}
	e.call("PUT", "/v1/plan", `{"containers":[],"routes":[]}`, http.StatusCreated)
	e.call("DELETE", "/v1/projects/demo/adopted/old-web-1", "", http.StatusNoContent)
	e.call("DELETE", "/v1/projects/demo/adopted/old-web-1", "", http.StatusNotFound)
}
