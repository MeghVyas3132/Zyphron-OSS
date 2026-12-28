//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// answers plays the agent.
func (e *env) answers(reply func(plan.Ask) plan.Answer) {
	go func() {
		for e.t.Context().Err() == nil {
			rec := do(e.t, e.h, "GET", "/v1/agent/asks?wait=1", e.agent, "")
			var q plan.Ask
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &q) != nil {
				continue
			}
			b, _ := json.Marshal(reply(q))
			do(e.t, e.h, "POST", "/v1/agent/asks/"+q.ID, e.agent, string(b))
		}
	}()
}

func TestImportAnApp(t *testing.T) {
	e := newEnv(t, 4096)
	found, _ := json.Marshal([]compose.Found{
		{Inspected: runtime.Inspected{Name: "shop-web-1", Image: "shop/web", ImageID: "sha256:" + strings.Repeat("a", 64), Running: true,
			Env: []string{"API_KEY=topsecret"}, Exposed: []string{"3000/tcp"}, Labels: map[string]string{compose.LabelService: "web"}}},
		{Inspected: runtime.Inspected{Name: "shop-db-1", Image: "postgres:17", Running: true, Labels: map[string]string{compose.LabelService: "db"}}}})
	stopped := make(chan string, 4)
	e.answers(func(q plan.Ask) plan.Answer {
		switch {
		case q.Power != nil:
			stopped <- q.Power.Container
			return plan.Answer{}
		case q.Existing != nil && q.Existing.App == "shop":
			return plan.Answer{Found: found}
		case q.Existing != nil && q.Existing.App == "":
			return plan.Answer{Existing: []plan.ExistingApp{{App: "shop", Name: "shop", Containers: []plan.ContainerInfo{{Name: "shop-web-1"}, {Name: "shop-db-1"}}}}}
		}
		return plan.Answer{}
	})

	rec := do(t, e.h, "GET", "/v1/existing/shop", e.owner, "")
	if b := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(b, "topsecret") || !strings.Contains(b, "API_KEY") {
		t.Fatalf("%d %s", rec.Code, b)
	}
	if rev, err := e.d.LatestRevision(t.Context()); err != nil || rev != 0 {
		t.Fatalf("a proposal changed something: revision %d, %v", rev, err)
	}
	e.call("GET", "/v1/existing/nope", "", http.StatusNotFound)
	e.call("POST", "/v1/existing/shop", `{"into":"Not A Name"}`, http.StatusUnprocessableEntity)

	e.call("POST", "/v1/existing/shop", `{"into":"shop"}`, http.StatusAccepted)
	p := e.plan()
	if len(p.Services) != 1 || len(p.Adopted) != 1 || p.Adopted[0].Name != "shop-db-1" {
		t.Fatalf("%+v", p)
	}
	v := p.Services[0].Candidate
	if v == nil {
		v = p.Services[0].Stable
	}
	if v == nil || v.Container.Env["API_KEY"] != "topsecret" {
		t.Fatalf("%+v", p.Services[0])
	}
	if rec := do(t, e.h, "GET", "/v1/existing", e.owner, ""); !strings.Contains(rec.Body.String(), `"projects":["shop"]`) {
		t.Fatal(rec.Body.String())
	}

	e.call("POST", "/v1/containers/shop-db-1/stop", "", http.StatusConflict)
	e.call("POST", "/v1/containers/shop-web-1/stop", "", http.StatusNoContent)
	if got := <-stopped; got != "shop-web-1" || len(stopped) != 0 {
		t.Fatalf("stopped %s", got)
	}
}
