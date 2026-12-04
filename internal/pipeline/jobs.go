package pipeline

import (
	"context"
	"io"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// JobDB is the job queue the agent works from (db.DB satisfies it).
type JobDB interface {
	CreateJob(ctx context.Context, j plan.Job) (string, error)
	JobLogs(ctx context.Context, id string, after int64) ([]db.LogChunk, error)
	JobStatus(ctx context.Context, id string) (db.JobState, error)
	CancelJob(ctx context.Context, id string) error
}

// AgentJobs runs jobs on the agent through the job queue.
type AgentJobs struct {
	DB   JobDB
	Poll time.Duration // how often output and status are read (default 1s)
}

// Run queues j, copies its output to logs as it arrives and returns how it
// ended. When ctx ends the job is cancelled and Run waits (up to a minute)
// for the agent to stop it.
func (a AgentJobs) Run(ctx context.Context, j plan.Job, logs io.Writer) (plan.JobResult, error) {
	poll := a.Poll
	if poll <= 0 {
		poll = time.Second
	}
	bk := context.WithoutCancel(ctx)
	id, err := a.DB.CreateJob(ctx, j)
	if err != nil {
		return plan.JobResult{}, err
	}
	var seq int64
	copyLogs := func() error {
		chunks, err := a.DB.JobLogs(bk, id, seq)
		if err != nil {
			return err
		}
		for _, c := range chunks {
			_, _ = logs.Write(c.Data)
			seq = c.Seq
		}
		return nil
	}
	cancelled := false
	var deadline time.Time
	for {
		if ctx.Err() != nil && !cancelled {
			cancelled = true
			deadline = time.Now().Add(time.Minute)
			if err := a.DB.CancelJob(bk, id); err != nil {
				return plan.JobResult{}, err
			}
		}
		if err := copyLogs(); err != nil {
			return plan.JobResult{}, err
		}
		st, err := a.DB.JobStatus(bk, id)
		if err != nil {
			return plan.JobResult{}, err
		}
		switch st.State {
		case db.JobPassed, db.JobFailed, db.JobCancelled:
			if err := copyLogs(); err != nil {
				return plan.JobResult{}, err
			}
			res := plan.JobResult{ExitCode: -1, Error: st.Error}
			if st.ExitCode != nil {
				res.ExitCode = *st.ExitCode
			}
			if st.State == db.JobCancelled || cancelled {
				res = plan.JobResult{ExitCode: -1, Error: "cancelled"}
			}
			return res, nil
		}
		if cancelled && time.Now().After(deadline) {
			return plan.JobResult{ExitCode: -1, Error: "cancelled"}, nil
		}
		wake := ctx.Done()
		if cancelled {
			wake = nil // already cancelled: only the poll interval paces the wait
		}
		select {
		case <-time.After(poll):
		case <-wake:
		}
	}
}
