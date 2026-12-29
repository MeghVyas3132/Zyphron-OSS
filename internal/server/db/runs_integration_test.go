//go:build integration

package db

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

var pipelineSteps = []string{"checkout", "test", "build", "release"}

func TestRunsRecordStepsAndLogs(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	id, err := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: "main", Branch: "main"}, pipelineSteps)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(d.SetRunStatus(ctx, id, "running"))
	must(d.SetRunSHA(ctx, id, "abc123"))
	must(d.SetStepStatus(ctx, id, "checkout", "running"))
	must(d.AppendRunLog(ctx, id, "checkout", []byte("=> checked out\n")))
	must(d.SetStepStatus(ctx, id, "checkout", "passed"))
	must(d.AppendRunLog(ctx, id, "test", []byte("ok\n")))
	r, err := d.GetRun(ctx, id)
	must(err)
	if r.SHA != "abc123" || r.Status != "running" || len(r.Steps) != 4 || r.Steps[0].Name != "checkout" ||
		r.Steps[0].Status != "passed" || r.Steps[0].StartedAt == nil || r.Steps[0].FinishedAt == nil || r.Steps[3].Status != "queued" {
		t.Fatalf("run %+v", r)
	}
	logs, err := d.RunLogs(ctx, id, 0)
	if err != nil || len(logs) != 2 || logs[0].Step != "checkout" || string(logs[1].Data) != "ok\n" {
		t.Fatalf("logs %+v, %v", logs, err)
	}
	if more, _ := d.RunLogs(ctx, id, logs[0].Seq); len(more) != 1 {
		t.Fatalf("logs after the first: %+v", more)
	}
	must(d.SetRunStatus(ctx, id, "passed"))
	if r, _ := d.GetRun(ctx, id); r.FinishedAt == nil {
		t.Fatal("a finished run has no finish time")
	}
	other, _ := d.CreateRun(ctx, Run{Project: "blog", Service: "web", Trigger: "manual", Ref: "main"}, pipelineSteps)
	runs, err := d.Runs(ctx, "shop", 10)
	if err != nil || len(runs) != 1 || runs[0].ID != id {
		t.Fatalf("shop's runs %+v, %v", runs, err)
	}
	if all, _ := d.Runs(ctx, "", 10); len(all) != 2 || all[0].ID != other {
		t.Fatalf("all runs, newest first: %+v", all)
	}
	if _, err := d.GetRun(ctx, "pnope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown run: %v", err)
	}
}

func TestRestartMarksRunsInterrupted(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	id, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: "main"}, pipelineSteps)
	_ = d.SetRunStatus(ctx, id, "running")
	_ = d.SetStepStatus(ctx, id, "checkout", "passed")
	_ = d.SetStepStatus(ctx, id, "test", "running")
	done, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: "main"}, pipelineSteps)
	_ = d.SetRunStatus(ctx, done, "passed")
	// The cut-off run's test job: the agent is told to stop it.
	running, _ := d.CreateJob(ctx, testJob())
	if _, ok, err := d.ClaimJob(ctx); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	queued, _ := d.CreateJob(ctx, testJob())
	// This server's own run goes on, with its job.
	own, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "api", Trigger: "push", Ref: "main"}, pipelineSteps)
	mine := testJob()
	mine.SourceDir = "/var/lib/zyphron/sources/" + own
	ownJob, err := d.CreateJob(ctx, mine)
	if err != nil {
		t.Fatal(err)
	}

	ids, err := d.InterruptRuns(ctx, []string{own})
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("interrupted %v, %v", ids, err)
	}
	r, _ := d.GetRun(ctx, id)
	if again, err := d.CutOffBefore(ctx, r); err != nil || again {
		t.Fatalf("cut off for the first time: %v, %v", again, err)
	}
	other := r
	other.ID = "another"
	if again, err := d.CutOffBefore(ctx, other); err != nil || !again {
		t.Fatalf("the same commit was cut off before: %v, %v", again, err)
	}
	if n, err := d.ActiveRunCount(ctx); err != nil || n != 1 {
		t.Fatalf("%d runs still active, want this server's own, %v", n, err)
	}
	if st, _ := d.JobStatus(ctx, ownJob); st.State != JobQueued {
		t.Fatalf("this server's own job is %s", st.State)
	}
	want := map[string]string{"checkout": "passed", "test": "interrupted", "build": "skipped", "release": "skipped"}
	for _, s := range r.Steps {
		if s.Status != want[s.Name] {
			t.Fatalf("step %s is %s, want %s", s.Name, s.Status, want[s.Name])
		}
	}
	if r.Status != "interrupted" || r.FinishedAt == nil {
		t.Fatalf("run %+v", r)
	}
	if r, _ := d.GetRun(ctx, done); r.Status != "passed" {
		t.Fatalf("a finished run became %s", r.Status)
	}
	if cancelled, err := d.AppendJobLog(ctx, running, nil); err != nil || !cancelled {
		t.Fatalf("running job not cancelled: %v, %v", cancelled, err)
	}
	if st, _ := d.JobStatus(ctx, queued); st.State != JobCancelled {
		t.Fatalf("queued job is %s", st.State)
	}
	if ids, err := d.InterruptRuns(ctx, nil); err != nil || len(ids) != 1 || ids[0] != own {
		t.Fatalf("at a start, with no runs of its own: %v, %v", ids, err)
	}
}

func TestRequireTests(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: 8080, Replicas: 1, RequireTests: true}); err != nil {
		t.Fatal(err)
	}
	if req, err := d.RequireTests(ctx, "shop", "web"); err != nil || !req {
		t.Fatalf("require_tests %v, %v", req, err)
	}
	snap, _ := d.Snapshot(ctx)
	if !snap.Projects[0].Services[0].RequireTests {
		t.Fatal("snapshot lost require_tests")
	}
	if _, err := d.RequireTests(ctx, "shop", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown service: %v", err)
	}
}

func TestActiveRuns(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	live, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: "main"}, pipelineSteps)
	done, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: "main"}, pipelineSteps)
	pr, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "pr", Ref: "x", PR: 4}, pipelineSteps)
	_, _ = d.CreateRun(ctx, Run{Project: "shop", Service: "api", Trigger: "push", Ref: "main"}, pipelineSteps)
	if err := d.SetRunStatus(ctx, done, "passed"); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{0: live, 4: pr} {
		if ids, err := d.ActiveRuns(ctx, "shop", "web", n); err != nil || len(ids) != 1 || ids[0] != want {
			t.Fatalf("active runs of %d: %v, %v; want [%s]", n, ids, err, want)
		}
	}
}

func TestSupersededPush(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	push := func(ref, before string) {
		t.Helper()
		if _, err := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: ref, Branch: "main", Before: before}, pipelineSteps); err != nil {
			t.Fatal(err)
		}
	}
	check := func(branch, ref string, want bool) {
		t.Helper()
		if got, err := d.Superseded(ctx, "shop", "web", branch, ref); err != nil || got != want {
			t.Fatalf("%s@%s: %v, %v", ref, branch, got, err)
		}
	}
	push("b", "a")
	check("main", "a", true)
	check("main", "b", false)
	check("dev", "a", false)
	check("main", "", false)
	push("a", "b") // forced back
	check("main", "b", false)
	push("b", "a") // and forward again
	push("c", "b")
	check("main", "b", false) // pushed twice, replaced twice: the next is a third push
	push("d", "c")
	push("e", "x")
	check("main", "x", true)
}

func TestReplacedRun(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	run := func(branch string) Run {
		t.Helper()
		id, err := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: "a", Branch: branch}, pipelineSteps)
		if err != nil {
			t.Fatal(err)
		}
		r, err := d.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	old, byHand, dev, last := run("main"), run(""), run("dev"), run("main")
	_ = run("")
	for _, c := range []struct {
		r    Run
		want bool
	}{{old, true}, {byHand, false}, {dev, false}, {last, false}} {
		if got, err := d.Replaced(ctx, c.r); err != nil || got != c.want {
			t.Fatalf("%+v: %v, %v", c.r, got, err)
		}
	}
}

// Of an output without end the beginning and the end are kept, of the run and
// of its job, and other runs keep theirs.
func TestEndlessOutputIsCut(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	id, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "web", Trigger: "push", Ref: "main"}, pipelineSteps)
	other, _ := d.CreateRun(ctx, Run{Project: "shop", Service: "api", Trigger: "push", Ref: "main"}, pipelineSteps)
	if err := d.AppendRunLog(ctx, other, "test", []byte("mine")); err != nil {
		t.Fatal(err)
	}
	job, err := d.CreateJob(ctx, testJob())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := d.ClaimJob(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	const chunks = 40
	for i := range chunks {
		b := bytes.Repeat([]byte{byte('A' + i)}, 512<<10)
		if err := d.AppendRunLog(ctx, id, "test", b); err != nil {
			t.Fatal(err)
		}
		if _, err := d.AppendJobLog(ctx, job, b); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, got [][]byte) {
		t.Helper()
		size, notes := 0, 0
		for _, b := range got {
			size += len(b)
			if bytes.Contains(b, []byte("not kept")) {
				notes++
			}
		}
		if size > keepLogHead+keepLogTail+100 || size < keepLogTail || notes != 1 || got[0][0] != 'A' || got[len(got)-1][0] != 'A'+chunks-1 {
			t.Fatalf("%s: %d bytes in %d chunks, %d notes", what, size, len(got), notes)
		}
	}
	runLogs, err := d.RunLogs(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	jobLogs, err := d.JobLogs(ctx, job, 0)
	if err != nil {
		t.Fatal(err)
	}
	var a, b [][]byte
	for _, l := range runLogs {
		a = append(a, l.Data)
	}
	for _, l := range jobLogs {
		b = append(b, l.Data)
	}
	check("run", a)
	check("job", b)
	if l, err := d.RunLogs(ctx, other, 0); err != nil || len(l) != 1 || string(l[0].Data) != "mine" {
		t.Fatalf("another run's output: %+v %v", l, err)
	}
}
