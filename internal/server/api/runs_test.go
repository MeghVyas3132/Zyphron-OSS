package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

type fakeRuns struct {
	active   int
	started  []pipeline.Request
	running  map[string]bool
	runs     map[string]db.Run
	logs     []db.RunLogChunk
	services map[string]bool

	cancelledPR string
	onCancelPR  func()
}

func (f *fakeRuns) CancelPR(project, service string, pr int) int {
	f.cancelledPR = fmt.Sprintf("%s/%s#%d", project, service, pr)
	if f.onCancelPR != nil {
		f.onCancelPR()
	}
	return 1
}

func (f *fakeRuns) Start(_ context.Context, req pipeline.Request) (string, error) {
	f.started = append(f.started, req)
	id := fmt.Sprintf("p%d", len(f.started))
	f.running[id] = true
	f.runs[id] = db.Run{ID: id, Project: req.Project, Service: req.Service, Status: "running"}
	return id, nil
}

func (f *fakeRuns) Cancel(id string) bool { ok := f.running[id]; delete(f.running, id); return ok }

func (f *fakeRuns) Runs(_ context.Context, project string, _ int) ([]db.Run, error) {
	var out []db.Run
	for _, r := range f.runs {
		if project == "" || r.Project == project {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeRuns) GetRun(_ context.Context, id string) (db.Run, error) {
	r, ok := f.runs[id]
	if !ok {
		return r, compile.ErrNotFound
	}
	return r, nil
}

func (f *fakeRuns) RunLogs(_ context.Context, id string, after int64) ([]db.RunLogChunk, error) {
	if _, ok := f.runs[id]; !ok {
		return nil, compile.ErrNotFound
	}
	var out []db.RunLogChunk
	for _, c := range f.logs {
		if c.Seq > after {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeRuns) RequireTests(_ context.Context, project, service string) (bool, error) {
	if !f.services[project+"/"+service] {
		return false, compile.ErrNotFound
	}
	return false, nil
}

func TestRunEndpoints(t *testing.T) {
	runs := &fakeRuns{running: map[string]bool{}, runs: map[string]db.Run{}, services: map[string]bool{"shop/web": true},
		logs: []db.RunLogChunk{{Seq: 1, Step: "checkout", Data: []byte("a\n")}, {Seq: 2, Step: "test", Data: []byte("b\n")}}}
	h := NewWith(Config{Store: newFake(), Runs: runs, RunStore: runs})

	if rec := do(t, h, "POST", "/v1/projects/shop/services/web/runs", "agent-t", `{"ref":"main"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("agent token started a run: %d", rec.Code)
	}
	if rec := do(t, h, "POST", "/v1/projects/shop/services/nope/runs", "owner-t", `{"ref":"main"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown service: %d", rec.Code)
	}
	if rec := do(t, h, "POST", "/v1/projects/shop/services/web/runs", "owner-t", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("no ref: %d", rec.Code)
	}
	rec := do(t, h, "POST", "/v1/projects/shop/services/web/runs", "owner-t", `{"ref":"main","repo":"/srv/git/shop"}`)
	var created struct{ ID string }
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.ID != "p1" {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	if got := runs.started[0]; got.Project != "shop" || got.Service != "web" || got.Ref != "main" || got.Repo != "/srv/git/shop" || got.Trigger != "manual" {
		t.Fatalf("request %+v", got)
	}

	var list []db.Run
	rec = do(t, h, "GET", "/v1/runs?project=shop", "owner-t", "")
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list) != 1 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/v1/runs/p1", "owner-t", ""); rec.Code != 200 {
		t.Fatalf("get: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/v1/runs/nope", "owner-t", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("get unknown: %d", rec.Code)
	}
	var chunks []db.RunLogChunk
	rec = do(t, h, "GET", "/v1/runs/p1/logs?after=1", "owner-t", "")
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &chunks) != nil || len(chunks) != 1 || string(chunks[0].Data) != "b\n" {
		t.Fatalf("logs: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/v1/runs/p1/logs?after=x", "owner-t", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad after: %d", rec.Code)
	}
	if rec := do(t, h, "POST", "/v1/runs/p1/cancel", "owner-t", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/runs/p1/cancel", "owner-t", ""); rec.Code != http.StatusConflict {
		t.Fatalf("cancel a finished run: %d", rec.Code)
	}
}

func (f *fakeRuns) ActiveRunCount(context.Context) (int, error) { return f.active, nil }

func TestBusyWithBuilds(t *testing.T) {
	runs := &fakeRuns{}
	h := NewWith(Config{Store: newFake(), Runs: runs, RunStore: runs})
	for n, want := range map[int]string{0: `{"busy":""}`, 1: `{"busy":"a build is running"}`, 3: `{"busy":"3 builds are running"}`} {
		runs.active = n
		if rec := do(t, h, "GET", "/v1/agent/busy", "agent-t", ""); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("%d: %d %s", n, rec.Code, rec.Body)
		}
	}
}
