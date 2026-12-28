//go:build integration

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/explain"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func TestExplain(t *testing.T) {
	e := newEnv(t, 4096)
	key := filepath.Join(t.TempDir(), "master.key")
	if _, err := secret.Generate(key); err != nil {
		t.Fatal(err)
	}
	box, err := secret.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	fail := true
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		asked = append(asked, string(b))
		if fail {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// A model that was talked into something can only say it.
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"DELETE /v1/projects/demo","tool_calls":[{"function":{"name":"delete"}}]}}]}`)
	}))
	defer model.Close()
	t.Setenv(explain.CustomEnv, model.URL)
	st := explain.NewStore(e.d, box)
	e.h, _ = NewServer(Config{Store: e.d, Model: e.d, Ops: e.d, Adopted: e.d, Explain: st,
		Base: compile.Base{Domain: "zyphron.test", Network: "zyphron", DefaultMemoryMB: 256}})
	e.answers(func(q plan.Ask) plan.Answer {
		if q.Logs == nil {
			t.Errorf("the agent was asked for more than logs: %+v", q)
			return plan.Answer{Error: "no"}
		}
		return plan.Answer{Logs: &plan.LogAnswer{Lines: []plan.LogLine{{At: time.Now(), Text: "db password=hunter2 refused"}}}}
	})
	e.setup()

	e.call("POST", "/v1/explain", `{"question":"why?"}`, http.StatusConflict)
	e.call("PUT", "/v1/explain", `{"provider":"custom","model":"m","key":"k"}`, http.StatusUnprocessableEntity)
	if got := e.call("GET", "/v1/explain", "", http.StatusOK); got["set"] != false {
		t.Fatal("kept a key that was refused")
	}
	fail = false
	e.call("PUT", "/v1/explain", `{"provider":"custom","model":"m","key":"topsecret"}`, http.StatusOK)
	if got := do(t, e.h, "GET", "/v1/explain", e.owner, "").Body.String(); strings.Contains(got, "topsecret") {
		t.Fatal(got)
	}

	evs := []release.Event{{ID: "oom-1", Service: "demo-web", Kind: "incident.service_down", Message: "no copy answers", At: time.Now().UTC()}}
	if _, err := e.d.RecordEvents(t.Context(), evs); err != nil {
		t.Fatal(err)
	}
	rev, _ := e.d.LatestRevision(t.Context())
	got := e.call("POST", "/v1/explain", `{"question":"Why is demo/web down?"}`, http.StatusOK)
	if got["answer"] != "DELETE /v1/projects/demo" {
		t.Fatal(got)
	}
	last := asked[len(asked)-1]
	for _, want := range []string{"no copy answers", "About demo/web", "refused", "Why is demo/web down?"} {
		if !strings.Contains(last, want) {
			t.Errorf("no %q in %s", want, last)
		}
	}
	if strings.Contains(last, "hunter2") || strings.Contains(last, `"tools"`) {
		t.Fatal(last)
	}

	rec := do(t, e.h, "GET", "/v1/incidents", e.owner, "")
	var list []struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatal(rec.Body)
	}
	b, _ := json.Marshal(map[string]any{"incident": list[0].ID})
	e.call("POST", "/v1/explain", string(b), http.StatusOK)
	if last = asked[len(asked)-1]; !strings.Contains(last, "The incident asked about") {
		t.Fatal(last)
	}
	if after, _ := e.d.LatestRevision(t.Context()); after != rev {
		t.Fatal("a question changed the plan")
	}
	e.call("DELETE", "/v1/explain", "", http.StatusNoContent)
	e.call("POST", "/v1/explain", `{"question":"why?"}`, http.StatusConflict)
}
