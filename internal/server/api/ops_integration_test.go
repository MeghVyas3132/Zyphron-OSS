//go:build integration

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

func (e *env) record(evs ...release.Event) {
	e.t.Helper()
	for i := range evs {
		if evs[i].At.IsZero() {
			evs[i].At = time.Now()
		}
		evs[i].ID = evs[i].Service + evs[i].Kind + evs[i].Subject + evs[i].At.String()
	}
	if _, err := e.d.RecordEvents(context.Background(), evs); err != nil {
		e.t.Fatal(err)
	}
}

func TestDeleteServiceAndProject(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	e.call("PUT", "/v1/projects/demo/services/db", `{"volumes":[{"source":"data","target":"/d"},{"source":"/etc/x","target":"/x"}]}`, http.StatusOK)
	e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)
	e.call("POST", "/v1/projects/demo/services/db/deploy", `{"image":"db:1"}`, http.StatusCreated)
	e.call("POST", "/v1/projects", `{"name":"other"}`, http.StatusCreated)
	e.call("PUT", "/v1/projects/other/services/api", `{"networks":["project:demo"]}`, http.StatusOK)
	e.record(release.Event{Service: "demo-db", Kind: "incident.service_down"}, release.Event{Service: "demo-db", Kind: "cron.failed", Subject: "x"},
		release.Event{Service: "demo-web", Kind: "incident.service_down"})

	e.call("DELETE", "/v1/projects/demo/services/nope", "", http.StatusNotFound)
	e.call("DELETE", "/v1/projects/nope", "", http.StatusNotFound)
	out := e.call("DELETE", "/v1/projects/demo/services/db", "", http.StatusOK)
	if v, _ := json.Marshal(out["kept_volumes"]); string(v) != `["data"]` {
		t.Errorf("kept volumes %s", v)
	}
	if got := <-e.gone; got != "demo/db" {
		t.Errorf("images freed for %s", got)
	}
	if p := e.plan(); len(p.Services) != 1 || p.Services[0].Name != "web" {
		t.Errorf("plan %+v", p.Services)
	}
	open, err := e.d.OpenProblems(context.Background())
	if err != nil || len(open) != 1 || open[0].Service != "demo-web" {
		t.Errorf("open problems %+v %v", open, err)
	}

	// Refused: another project is linked to it, or it holds adopted containers.
	if out := e.call("DELETE", "/v1/projects/demo", "", http.StatusConflict); !strings.Contains(out["error"].(string), "other/api") {
		t.Errorf("%v", out)
	}
	e.call("PUT", "/v1/projects/other/services/api", `{"networks":[]}`, http.StatusOK)
	e.call("POST", "/v1/projects/demo/adopted", `{"name":"legacy-db"}`, http.StatusCreated)
	if out := e.call("DELETE", "/v1/projects/demo", "", http.StatusConflict); !strings.Contains(out["error"].(string), "legacy-db") {
		t.Errorf("%v", out)
	}
	e.record(release.Event{Service: "demo-legacy-db", Kind: "incident.adopted_missing"})
	e.call("DELETE", "/v1/projects/demo/adopted/legacy-db", "", http.StatusNoContent)
	e.call("DELETE", "/v1/projects/demo", "", http.StatusOK)
	if open, err := e.d.OpenProblems(context.Background()); err != nil || len(open) != 0 {
		t.Errorf("still open: %+v %v", open, err)
	}
	p := e.plan()
	if len(p.Services) != 0 || slices.ContainsFunc(p.Routes, func(r plan.Route) bool { return slices.Contains(r.Hosts, "demo.zyphron.test") }) {
		t.Errorf("plan after: %+v", p)
	}
	e.call("POST", "/v1/projects", `{"name":"demo"}`, http.StatusCreated) // the name is free again

	// Zyphron does not delete itself.
	e.call("POST", "/v1/projects", `{"name":"zyphron"}`, http.StatusCreated)
	e.call("PUT", "/v1/projects/zyphron/services/server", `{"port":7800}`, http.StatusOK)
	e.call("DELETE", "/v1/projects/zyphron/services/server", "", http.StatusConflict)
	e.call("DELETE", "/v1/projects/zyphron", "", http.StatusConflict)
}

// The agent's token does not delete.
func TestDeleteNeedsTheOwner(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	for _, path := range []string{"/v1/projects/demo", "/v1/projects/demo/services/web"} {
		if rec := do(t, e.h, "DELETE", path, e.agent, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with the agent's token: %d", path, rec.Code)
		}
	}
	for _, path := range []string{"/v1/status", "/v1/incidents", "/v1/report"} {
		if rec := do(t, e.h, "GET", path, e.agent, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with the agent's token: %d", path, rec.Code)
		}
	}
}

func TestStatusIncidentsReport(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	st := e.call("GET", "/v1/status", "", http.StatusOK)
	if st["ok"] != false || st["agent_late"] != true {
		t.Errorf("without an agent: %v", st)
	}
	if rec := do(t, e.h, "POST", "/v1/agent/status", e.agent, `{"revision":1,"observed_at":"2026-12-01T00:00:00Z","host":{"memory_total":100,"memory_available":50}}`); rec.Code != http.StatusNoContent {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if st = e.call("GET", "/v1/status", "", http.StatusOK); st["ok"] != true {
		t.Errorf("all well: %v", st)
	}
	now := time.Now()
	e.record(release.Event{Service: "demo-web", Kind: "incident.service_down", At: now.Add(-time.Hour)},
		release.Event{Service: "demo-web", Kind: "care.restarted", At: now.Add(-50 * time.Minute)})
	st = e.call("GET", "/v1/status", "", http.StatusOK)
	if s := st["services"].([]any)[0].(map[string]any); st["ok"] != false || s["state"] != "problem" {
		t.Errorf("with a problem: %v", st)
	}
	list := func(q string) []ops.Incident {
		var out []ops.Incident
		rec := do(t, e.h, "GET", "/v1/incidents"+q, e.owner, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v", rec.Body, err)
		}
		return out
	}
	if got := list(""); len(got) != 1 || got[0].EndedAt != nil || len(got[0].Events) != 2 {
		t.Errorf("%+v", got)
	}
	e.record(release.Event{Service: "demo-web", Kind: "incident.service_down.resolved"})
	if got := list("?days=1"); len(got) != 1 || got[0].EndedAt == nil {
		t.Errorf("%+v", got)
	}
	e.call("GET", "/v1/incidents?days=0", "", http.StatusBadRequest)
	rep := e.call("GET", "/v1/report", "", http.StatusOK)
	if rep["incidents"] != 1.0 || rep["restarts"] != 1.0 || !strings.Contains(rep["text"].(string), "demo-web: 1, 1h 0m") {
		t.Errorf("%v", rep)
	}
}

// A site that was down and is not checked any more is no open incident.
func TestSiteDownEndsWhenItIsNoLongerChecked(t *testing.T) {
	e := newEnv(t, 0)
	watch, _ := e.d.CreateToken(context.Background(), "watch")
	beat := func(body string) {
		if rec := do(t, e.h, "POST", "/v1/watch/heartbeat", watch, body); rec.Code != http.StatusNoContent {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	beat(`{"probes":[{"url":"https://a.test/","ok":false},{"url":"https://b.test/","ok":false}]}`)
	beat(`{"probes":[{"url":"https://b.test/","ok":false}]}`)
	evs, err := e.d.IncidentEvents(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var open []string
	for _, i := range ops.Incidents(evs) {
		if i.EndedAt == nil {
			open = append(open, i.Name())
		}
	}
	if !slices.Equal(open, []string{"https://b.test/"}) {
		t.Errorf("open: %v of %+v", open, evs)
	}
}

// A client that hangs up mid-way does not leave a service deleted but running.
func TestDeleteOutlivesItsClient(t *testing.T) {
	e := newEnv(t, 0)
	e.setup()
	e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"web:1"}`, http.StatusCreated)

	req := httptest.NewRequest("DELETE", "/v1/projects/demo/services/web", nil)
	req.Header.Set("Authorization", "Bearer "+e.owner)
	ctx, cancel := context.WithCancel(req.Context())
	stop := time.AfterFunc(3*time.Millisecond, cancel)
	defer stop.Stop()
	defer cancel()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req.WithContext(ctx))
	snap, err := e.d.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if inDB, inPlan := len(snap.Projects[0].Services), len(e.plan().Services); inDB != inPlan {
		t.Errorf("%d in the database, %d in the plan (answer %d)", inDB, inPlan, rec.Code)
	}
}
