package pipeline

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// jobQueue plays the database and the agent: a job produces two log chunks,
// then finishes with exit code 2, unless it is cancelled first.
type jobQueue struct {
	mu          sync.Mutex
	created     []plan.Job
	cancelled   bool
	polls       int
	hang        bool
	afterCancel []time.Time // when status was read after the cancel
	down        int         // so many more reads of the status fail
}

func (q *jobQueue) CreateJob(_ context.Context, j plan.Job) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.created = append(q.created, j)
	return "j1", nil
}

func (q *jobQueue) JobLogs(_ context.Context, _ string, after int64) ([]db.LogChunk, error) {
	all := []db.LogChunk{{Seq: 1, Data: []byte("one\n")}, {Seq: 2, Data: []byte("two\n")}}
	var out []db.LogChunk
	for _, c := range all {
		if c.Seq > after {
			out = append(out, c)
		}
	}
	return out, nil
}

func (q *jobQueue) JobStatus(context.Context, string) (db.JobState, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.down > 0 {
		q.down--
		return db.JobState{}, errors.New("the database system is starting up")
	}
	q.polls++
	switch {
	case q.cancelled && len(q.afterCancel) >= 5:
		return db.JobState{State: db.JobCancelled, Error: "cancelled"}, nil
	case q.cancelled:
		q.afterCancel = append(q.afterCancel, time.Now())
		return db.JobState{State: db.JobCancelling}, nil
	case q.hang || q.polls < 3:
		return db.JobState{State: db.JobRunning}, nil
	}
	code := 2
	return db.JobState{State: db.JobFailed, ExitCode: &code}, nil
}

func (q *jobQueue) CancelJob(context.Context, string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.cancelled = true
	return nil
}

func TestAgentJobsStreamLogsAndResult(t *testing.T) {
	q := &jobQueue{}
	jobs := AgentJobs{DB: q, Poll: 10 * time.Millisecond}
	var logs bytes.Buffer
	res, err := jobs.Run(context.Background(), plan.Job{Image: "alpine:3.22", Cmd: []string{"false"}}, &logs)
	if err != nil || res.ExitCode != 2 {
		t.Fatalf("result %+v, %v", res, err)
	}
	if logs.String() != "one\ntwo\n" {
		t.Fatalf("logs %q (each chunk once, in order)", logs.String())
	}
}

func TestAgentJobsCancelWithContext(t *testing.T) {
	q := &jobQueue{hang: true}
	jobs := AgentJobs{DB: q, Poll: 10 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	res, err := jobs.Run(ctx, plan.Job{Image: "alpine:3.22", Cmd: []string{"sleep", "300"}}, &bytes.Buffer{})
	if err != nil || res.ExitCode != -1 || res.Error != "cancelled" {
		t.Fatalf("result %+v, %v", res, err)
	}
	if !q.cancelled {
		t.Fatal("the job was not cancelled in the database")
	}
	for i := 1; i < len(q.afterCancel); i++ {
		if gap := q.afterCancel[i].Sub(q.afterCancel[i-1]); gap < 5*time.Millisecond {
			t.Fatalf("status read again after %s at a 10ms poll: busy loop after cancel", gap)
		}
	}
}

// The agent runs the job on while the database restarts, so the run goes on too.
func TestAgentJobsWaitForTheDatabase(t *testing.T) {
	q := &jobQueue{down: 3}
	var logs bytes.Buffer
	res, err := AgentJobs{DB: q, Poll: 10 * time.Millisecond}.Run(context.Background(), plan.Job{Image: "alpine:3.22", Cmd: []string{"false"}}, &logs)
	if err != nil || res.ExitCode != 2 || logs.String() != "one\ntwo\n" {
		t.Fatalf("result %+v, %v, logs %q", res, err, logs.String())
	}
}
