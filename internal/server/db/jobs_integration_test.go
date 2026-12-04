//go:build integration

package db

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func testJob() plan.Job {
	return plan.Job{Image: "alpine:3.22", Cmd: []string{"echo", "hi"}, Workdir: "/src", TimeoutSec: 60}
}

func TestOnlyOneAgentClaimsAJob(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	id, err := d.CreateJob(ctx, testJob())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []string
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			j, ok, err := d.ClaimJob(ctx)
			if err != nil {
				t.Error(err)
				return
			}
			if ok {
				mu.Lock()
				got = append(got, j.ID)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(got) != 1 || got[0] != id {
		t.Fatalf("claims = %v, want exactly [%s]", got, id)
	}
	if st, err := d.JobStatus(ctx, id); err != nil || st.State != JobRunning {
		t.Fatalf("status %+v, %v", st, err)
	}
}

func TestJobLifecycle(t *testing.T) {
	d := open(t)
	ctx := context.Background()

	// A waiting claim returns as soon as a job is queued.
	claimed := make(chan plan.Job, 1)
	go func() {
		wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		j, ok, err := d.WaitForJob(wctx)
		if err == nil && ok {
			claimed <- j
		}
		close(claimed)
	}()
	time.Sleep(300 * time.Millisecond)
	id, err := d.CreateJob(ctx, testJob())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case j := <-claimed:
		if j.ID != id || j.Image != "alpine:3.22" || j.Workdir != "/src" {
			t.Fatalf("claimed %+v", j)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiting claim never woke")
	}

	for _, chunk := range []string{"one\n", "two\n"} {
		if cancelled, err := d.AppendJobLog(ctx, id, []byte(chunk)); err != nil || cancelled {
			t.Fatalf("append: %v %v", cancelled, err)
		}
	}
	logs, err := d.JobLogs(ctx, id, 0)
	if err != nil || len(logs) != 2 || string(logs[0].Data)+string(logs[1].Data) != "one\ntwo\n" {
		t.Fatalf("logs %+v, %v", logs, err)
	}
	if more, _ := d.JobLogs(ctx, id, logs[0].Seq); len(more) != 1 {
		t.Fatalf("logs after the first: %+v", more)
	}
	if err := d.FinishJob(ctx, id, 3, ""); err != nil {
		t.Fatal(err)
	}
	st, err := d.JobStatus(ctx, id)
	if err != nil || st.State != JobFailed || st.ExitCode == nil || *st.ExitCode != 3 || st.FinishedAt == nil {
		t.Fatalf("status %+v, %v", st, err)
	}
	if _, err := d.AppendJobLog(ctx, "jnope", []byte("x")); !errors.Is(err, ErrNoJob) {
		t.Fatalf("unknown job: %v", err)
	}
}

func TestCancelJob(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	// A queued job is cancelled at once and never claimed.
	queued, _ := d.CreateJob(ctx, testJob())
	if err := d.CancelJob(ctx, queued); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := d.ClaimJob(ctx); ok {
		t.Fatal("a cancelled job was claimed")
	}
	// A running job is cancelled when the agent next reports.
	id, _ := d.CreateJob(ctx, testJob())
	if _, ok, _ := d.ClaimJob(ctx); !ok {
		t.Fatal("no claim")
	}
	if err := d.CancelJob(ctx, id); err != nil {
		t.Fatal(err)
	}
	if cancelled, err := d.AppendJobLog(ctx, id, nil); err != nil || !cancelled {
		t.Fatalf("agent not told: %v %v", cancelled, err)
	}
	if err := d.FinishJob(ctx, id, -1, "cancelled"); err != nil {
		t.Fatal(err)
	}
	for _, j := range []string{queued, id} {
		if st, _ := d.JobStatus(ctx, j); st.State != JobCancelled {
			t.Fatalf("%s: state %q", j, st.State)
		}
	}
	if err := d.CancelJob(ctx, "jnope"); !errors.Is(err, ErrNoJob) {
		t.Fatalf("unknown job: %v", err)
	}
}

func TestSilentAgentLosesJob(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	id, _ := d.CreateJob(ctx, testJob())
	if _, ok, _ := d.ClaimJob(ctx); !ok {
		t.Fatal("no claim")
	}
	if _, err := d.pool.Exec(ctx, `update jobs set seen_at = now() - interval '10 minutes' where id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ClaimJob(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ := d.JobStatus(ctx, id)
	if st.State != JobFailed || st.Error == "" {
		t.Fatalf("a job whose agent went silent is %+v", st)
	}
}
