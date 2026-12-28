//go:build integration

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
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

func TestTokens(t *testing.T) {
	e := newEnv(t, 4096)
	e.call("POST", "/v1/tokens", `{"name":" "}`, http.StatusUnprocessableEntity)
	tok, _ := e.call("POST", "/v1/tokens", `{"name":"laptop"}`, http.StatusCreated)["token"].(string)
	if rec := do(t, e.h, "GET", "/v1/events", tok, ""); rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	rec := do(t, e.h, "GET", "/v1/tokens", e.owner, "")
	var list []db.Token
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 3 || strings.Contains(rec.Body.String(), tok) {
		t.Fatalf("%v %s", err, rec.Body)
	}
	for _, x := range list {
		path := fmt.Sprintf("/v1/tokens/%d", x.ID)
		switch {
		case x.Kind == db.KindAgent:
			e.call("DELETE", path, "", http.StatusNotFound)
		case x.Name == "laptop":
			if x.LastUsedAt == nil {
				t.Error("use not noted")
			}
			e.call("DELETE", path, "", http.StatusNoContent)
			e.call("DELETE", path, "", http.StatusNotFound)
		}
	}
	if rec := do(t, e.h, "GET", "/v1/events", tok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a revoked token still works: %d", rec.Code)
	}
	e.call("GET", "/v1/events", "", http.StatusOK)
}

func TestZyphronsOwnVersion(t *testing.T) {
	e := newEnv(t, 4096)
	asked := make(chan plan.Ask, 8)
	e.answers(func(q plan.Ask) plan.Answer {
		asked <- q
		if q.Update.Install {
			return plan.Answer{Error: "there is nothing newer to install"}
		}
		return plan.Answer{Update: &plan.UpdateStatus{Version: "0.3.0", Available: "0.4.0"}}
	})
	if got := e.call("GET", "/v1/update?check=true", "", http.StatusOK); got["available"] != "0.4.0" || !(<-asked).Update.Check {
		t.Fatal(got)
	}
	e.call("PUT", "/v1/update", `{"channel":"beta","mode":"window","at":"03:30","zone":"Europe/Paris"}`, http.StatusOK)
	if p := (<-asked).Update.Policy; p == nil || *p != (plan.UpdatePolicy{Channel: "beta", Mode: "window", At: "03:30", Zone: "Europe/Paris"}) {
		t.Fatalf("%+v", p)
	}
	e.call("PUT", "/v1/update", `{"chanel":"beta"}`, http.StatusBadRequest)
	e.call("DELETE", "/v1/update", "", http.StatusOK)
	if q := <-asked; !q.Update.Cancel {
		t.Fatalf("%+v", q.Update)
	}
	e.call("POST", "/v1/update", "", http.StatusUnprocessableEntity)
	for _, m := range []string{"GET", "PUT", "POST", "DELETE"} {
		if rec := do(t, e.h, m, "/v1/update", e.agent, "{}"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s with the agent's token: %d", m, rec.Code)
		}
	}
}

func TestRebootAndDisk(t *testing.T) {
	e := newEnv(t, 4096)
	asked := make(chan plan.Ask, 8)
	e.answers(func(q plan.Ask) plan.Answer {
		asked <- q
		return plan.Answer{Reboot: &plan.RebootStatus{Needed: true}, Disk: &plan.DiskStatus{Images: 3}}
	})
	e.call("POST", "/v1/projects", `{"name":"demo"}`, http.StatusCreated)
	e.call("PUT", "/v1/projects/demo/services/web", `{"port":80}`, http.StatusOK)
	image := "sha256:" + strings.Repeat("a", 64)
	e.call("POST", "/v1/projects/demo/services/web/deploy", `{"image":"`+image+`"}`, http.StatusCreated)
	if got := e.call("GET", "/v1/server/reboot", "", http.StatusOK); got["needed"] != true || (<-asked).Reboot.At.IsZero() != true {
		t.Fatal(got)
	}
	e.call("POST", "/v1/server/reboot", "", http.StatusOK)
	if q := <-asked; time.Since(q.Reboot.At) > time.Minute || q.Reboot.Cancel {
		t.Fatalf("%+v", q.Reboot)
	}
	e.call("DELETE", "/v1/server/reboot", "", http.StatusOK)
	if q := <-asked; !q.Reboot.Cancel || !q.Reboot.At.IsZero() {
		t.Fatalf("%+v", q.Reboot)
	}
	e.call("GET", "/v1/server/disk", "", http.StatusOK)
	if q := <-asked; q.Disk.Clean || !slices.Contains(q.Disk.Keep, image) {
		t.Fatalf("%+v", q.Disk)
	}
	e.call("POST", "/v1/server/disk/clean?all=true", "", http.StatusOK)
	if q := <-asked; !q.Disk.Clean || !q.Disk.All || !slices.Contains(q.Disk.Keep, image) {
		t.Fatalf("%+v", q.Disk)
	}
}

func TestDrillsAreAskedOfTheAgent(t *testing.T) {
	e := newEnv(t, 4096)
	asked := make(chan plan.Ask, 8)
	e.answers(func(q plan.Ask) plan.Answer {
		asked <- q
		if q.Drill.Start != nil && q.Drill.Start.Service == "busy" {
			return plan.Answer{Error: "not now: a backup is running"}
		}
		return plan.Answer{Drill: &plan.DrillStatus{Running: true, Doing: "5 requests a second"}}
	})
	// Where it goes is said by the address, not by the body.
	if got := e.call("POST", "/v1/projects/demo/services/web/drill", `{"kind":"load","path":"/x","project":"other","service":"db"}`, http.StatusOK); got["running"] != true {
		t.Fatal(got)
	}
	if q := (<-asked).Drill; *q.Start != (plan.Drill{Kind: "load", Path: "/x", Project: "demo", Service: "web"}) || q.Stop {
		t.Fatalf("%+v", q.Start)
	}
	e.call("POST", "/v1/projects/demo/services/busy/drill", `{"kind":"kill"}`, http.StatusUnprocessableEntity)
	<-asked
	e.call("GET", "/v1/drill", "", http.StatusOK)
	if q := (<-asked).Drill; q.Start != nil || q.Stop {
		t.Fatalf("%+v", q)
	}
	e.call("DELETE", "/v1/drill", "", http.StatusOK)
	if q := (<-asked).Drill; !q.Stop {
		t.Fatalf("%+v", q)
	}
	if rec := do(t, e.h, "POST", "/v1/projects/demo/services/web/drill", e.agent, `{"kind":"kill"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("with the agent's token: %d", rec.Code)
	}
}
