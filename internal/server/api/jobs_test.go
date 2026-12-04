package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// fakeJobs is an in-memory JobStore.
type fakeJobs struct {
	mu       sync.Mutex
	queue    []plan.Job
	state    map[string]string
	logs     map[string]string
	results  map[string]plan.JobResult
	lastWait bool
}

func newFakeJobs(jobs ...plan.Job) *fakeJobs {
	f := &fakeJobs{state: map[string]string{}, logs: map[string]string{}, results: map[string]plan.JobResult{}}
	for _, j := range jobs {
		f.queue = append(f.queue, j)
		f.state[j.ID] = "queued"
	}
	return f
}

func (f *fakeJobs) WaitForJob(ctx context.Context) (plan.Job, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, f.lastWait = ctx.Deadline()
	if len(f.queue) == 0 {
		return plan.Job{}, false, nil
	}
	j := f.queue[0]
	f.queue = f.queue[1:]
	f.state[j.ID] = "running"
	return j, true, nil
}

func (f *fakeJobs) AppendJobLog(_ context.Context, id string, chunk []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.state[id] {
	case "running", "cancelling":
		f.logs[id] += string(chunk)
		return f.state[id] == "cancelling", nil
	}
	return false, plan.ErrNoJob
}

func (f *fakeJobs) FinishJob(_ context.Context, id string, code int, msg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.state[id]; s != "running" && s != "cancelling" {
		return plan.ErrNoJob
	}
	f.state[id] = "done"
	f.results[id] = plan.JobResult{ExitCode: code, Error: msg}
	return nil
}

func (f *fakeJobs) CancelJob(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.state[id]; !ok {
		return plan.ErrNoJob
	}
	if f.state[id] == "running" {
		f.state[id] = "cancelling"
	}
	return nil
}

func TestJobEndpoints(t *testing.T) {
	jobs := newFakeJobs(plan.Job{ID: "j1", Image: "alpine:3.22", Cmd: []string{"true"}})
	h := NewWith(Config{Store: newFake(), Jobs: jobs})

	// Agent endpoints take the agent token only; cancel takes the owner's.
	for _, path := range []string{"/v1/agent/jobs?wait=0"} {
		if rec := do(t, h, "GET", path, "owner-t", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("owner token on %s: %d", path, rec.Code)
		}
	}
	if rec := do(t, h, "POST", "/v1/jobs/j1/cancel", "agent-t", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("agent token cancelled a job: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/v1/agent/jobs?wait=61", "agent-t", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("wait=61: %d", rec.Code)
	}

	rec := do(t, h, "GET", "/v1/agent/jobs?wait=1", "agent-t", "")
	var j plan.Job
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil || j.ID != "j1" || j.Image != "alpine:3.22" {
		t.Fatalf("claim: %d %s", rec.Code, rec.Body)
	}
	if !jobs.lastWait {
		t.Fatal("the long poll has no deadline")
	}
	if rec := do(t, h, "GET", "/v1/agent/jobs?wait=0", "agent-t", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("empty queue: %d", rec.Code)
	}

	var ack struct{ Cancelled bool }
	rec = do(t, h, "POST", "/v1/agent/jobs/j1/logs", "agent-t", "line one\n")
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &ack) != nil || ack.Cancelled {
		t.Fatalf("logs: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/jobs/j1/cancel", "owner-t", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "POST", "/v1/agent/jobs/j1/logs", "agent-t", "")
	if json.Unmarshal(rec.Body.Bytes(), &ack) != nil || !ack.Cancelled {
		t.Fatalf("the agent was not told to stop: %s", rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/agent/jobs/j1/result", "agent-t", `{"exit_code":-1,"error":"cancelled"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("result: %d %s", rec.Code, rec.Body)
	}
	if got := jobs.results["j1"]; got.ExitCode != -1 || got.Error != "cancelled" || jobs.logs["j1"] != "line one\n" {
		t.Fatalf("stored %+v, logs %q", got, jobs.logs["j1"])
	}
	// A finished or unknown job: 404, so the agent stops.
	for _, path := range []string{"/v1/agent/jobs/j1/logs", "/v1/agent/jobs/j1/result", "/v1/agent/jobs/nope/logs"} {
		if rec := do(t, h, "POST", path, "agent-t", `{"exit_code":0}`); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	if rec := do(t, h, "POST", "/v1/jobs/nope/cancel", "owner-t", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("cancel unknown: %d", rec.Code)
	}
}
