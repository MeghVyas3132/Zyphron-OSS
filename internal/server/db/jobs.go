package db

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Job states.
const (
	JobQueued     = "queued"
	JobRunning    = "running"
	JobCancelling = "cancelling"
	JobPassed     = "passed"
	JobFailed     = "failed"
	JobCancelled  = "cancelled"
)

// ErrNoJob means no job has that id, or it has already finished.
var ErrNoJob = plan.ErrNoJob

// jobLostAfter is how long a running job may go without word from its agent
// (the agent reports at least every few seconds) before it is failed.
const jobLostAfter = 2 * time.Minute

const jobChannel = "zyphron_jobs"

// JobState is a job's progress as the server knows it.
type JobState struct {
	State      string     `json:"state"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Error      string     `json:"error,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// LogChunk is a piece of a job's output.
type LogChunk struct {
	Seq  int64     `json:"seq"`
	Data []byte    `json:"data"`
	At   time.Time `json:"at"`
}

func newJobID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "j" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))[:9]
}

// CreateJob queues j and wakes a waiting agent. It returns the job's id.
func (d *DB) CreateJob(ctx context.Context, j plan.Job) (string, error) {
	j.ID = newJobID()
	if err := j.Validate(); err != nil {
		return "", err
	}
	spec, err := json.Marshal(j)
	if err != nil {
		return "", err
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `insert into jobs (id, spec) values ($1, $2)`, j.ID, spec); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, "select pg_notify($1, $2)", jobChannel, j.ID); err != nil {
		return "", err
	}
	return j.ID, tx.Commit(ctx)
}

// ClaimJob hands the oldest queued job to the caller, at most once. It also
// fails running jobs whose agent has gone silent.
func (d *DB) ClaimJob(ctx context.Context) (plan.Job, bool, error) {
	if _, err := d.pool.Exec(ctx, `update jobs set state = case when state = 'cancelling' then 'cancelled' else 'failed' end,
		exit_code = -1, finished_at = now(), error = $1
		where state in ('running', 'cancelling') and seen_at < now() - make_interval(secs => $2)`,
		"the agent stopped reporting on this job (restarted or lost)", jobLostAfter.Seconds()); err != nil {
		return plan.Job{}, false, err
	}
	var spec []byte
	err := d.pool.QueryRow(ctx, `update jobs set state = 'running', claimed_at = now(), seen_at = now()
		where id = (select id from jobs where state = 'queued' order by created_at, id for update skip locked limit 1)
		returning spec`).Scan(&spec)
	if errors.Is(err, pgx.ErrNoRows) {
		return plan.Job{}, false, nil
	}
	if err != nil {
		return plan.Job{}, false, err
	}
	var j plan.Job
	if err := json.Unmarshal(spec, &j); err != nil {
		return plan.Job{}, false, fmt.Errorf("job spec: %w", err)
	}
	return j, true, nil
}

// WaitForJob claims a job, waiting until one is queued or ctx ends (ok false).
func (d *DB) WaitForJob(ctx context.Context) (plan.Job, bool, error) {
	if j, ok, err := d.ClaimJob(ctx); err != nil || ok {
		return j, ok, err
	}
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return plan.Job{}, false, nil
		}
		return plan.Job{}, false, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "listen "+jobChannel); err != nil {
		return plan.Job{}, false, err
	}
	defer conn.Exec(context.Background(), "unlisten "+jobChannel) //nolint:errcheck
	for {
		// Checked after LISTEN too, so a job queued in between is not missed.
		if j, ok, err := d.ClaimJob(ctx); err != nil || ok {
			return j, ok, err
		}
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			if ctx.Err() != nil {
				return plan.Job{}, false, nil
			}
			return plan.Job{}, false, err
		}
	}
}

// AppendJobLog stores a chunk of output (none is a heartbeat) from the agent
// running job id. cancelled tells the agent to stop the job.
func (d *DB) AppendJobLog(ctx context.Context, id string, chunk []byte) (cancelled bool, err error) {
	var state string
	err = d.pool.QueryRow(ctx, `update jobs set seen_at = now() where id = $1 and state in ('running', 'cancelling') returning state`,
		id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNoJob
	}
	if err != nil {
		return false, err
	}
	if len(chunk) > 0 {
		var seq int64
		if err := d.pool.QueryRow(ctx, `insert into job_logs (job_id, data) values ($1, $2) returning seq`, id, chunk).Scan(&seq); err != nil {
			return false, err
		}
		if err := d.trimLog(ctx, "job_logs", "job_id", "data", id, seq, len(chunk)); err != nil {
			return false, err
		}
	}
	return state == JobCancelling, nil
}

// FinishJob records how a running job ended.
func (d *DB) FinishJob(ctx context.Context, id string, exitCode int, errMsg string) error {
	tag, err := d.pool.Exec(ctx, `update jobs set
		state = case when state = 'cancelling' then 'cancelled' when $2 = 0 and $3 = '' then 'passed' else 'failed' end,
		exit_code = $2, error = $3, finished_at = now()
		where id = $1 and state in ('running', 'cancelling')`, id, exitCode, errMsg)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNoJob
	}
	return nil
}

// CancelJob cancels a queued job at once; a running one is stopped by its
// agent, which learns of it on its next report. Finished jobs are left as they are.
func (d *DB) CancelJob(ctx context.Context, id string) error {
	var state string
	err := d.pool.QueryRow(ctx, `update jobs set
		state = case when state = 'queued' then 'cancelled' when state = 'running' then 'cancelling' else state end,
		finished_at = case when state = 'queued' then now() else finished_at end
		where id = $1 returning state`, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoJob
	}
	return err
}

// JobStatus returns a job's state.
func (d *DB) JobStatus(ctx context.Context, id string) (JobState, error) {
	var st JobState
	err := d.pool.QueryRow(ctx, `select state, exit_code, error, created_at, finished_at from jobs where id = $1`, id).
		Scan(&st.State, &st.ExitCode, &st.Error, &st.CreatedAt, &st.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, ErrNoJob
	}
	return st, err
}

// JobLogs returns job id's output after sequence number after, oldest first.
func (d *DB) JobLogs(ctx context.Context, id string, after int64) ([]LogChunk, error) {
	rows, err := d.pool.Query(ctx, `select seq, data, at from job_logs where job_id = $1 and seq > $2 order by seq`, id, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (LogChunk, error) {
		var c LogChunk
		err := r.Scan(&c.Seq, &c.Data, &c.At)
		return c, err
	})
}
