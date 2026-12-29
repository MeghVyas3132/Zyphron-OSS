package db

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Run is a pipeline run as stored.
type Run struct {
	ID         string     `json:"id"`
	Project    string     `json:"project"`
	Service    string     `json:"service"`
	Trigger    string     `json:"trigger"`
	Ref        string     `json:"ref,omitempty"`
	SHA        string     `json:"sha,omitempty"`
	Branch     string     `json:"branch,omitempty"`
	PR         int        `json:"pr,omitempty"`
	Repo       string     `json:"repo,omitempty"`
	Before     string     `json:"before,omitempty"` // the commit a push replaced
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Steps      []Step     `json:"steps,omitempty"`
}

// Step is one step of a run.
type Step struct {
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// RunLogChunk is a piece of a run's output.
type RunLogChunk struct {
	Seq  int64     `json:"seq"`
	Step string    `json:"step"`
	Data []byte    `json:"data"`
	At   time.Time `json:"at"`
}

// active statuses; anything else is final.
const activeStatuses = "'queued', 'running'"

func newRunID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "p" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))[:9]
}

// CreateRun stores a queued run with its steps, all queued, in order.
func (d *DB) CreateRun(ctx context.Context, r Run, steps []string) (string, error) {
	id := newRunID()
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `insert into runs (id, project, service, trigger, ref, branch, pr, repo, before_sha)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, r.Project, r.Service, r.Trigger, r.Ref, r.Branch, r.PR, r.Repo, r.Before); err != nil {
			return err
		}
		for i, s := range steps {
			if _, err := tx.Exec(ctx, `insert into steps (run_id, name, position) values ($1, $2, $3)`, id, s, i); err != nil {
				return err
			}
		}
		return nil
	})
	return id, err
}

// SetRunStatus records a run's status; a final one sets its finish time.
func (d *DB) SetRunStatus(ctx context.Context, id, status string) error {
	return d.execOne(ctx, `update runs set status = $2,
		finished_at = case when $2 in (`+activeStatuses+`) then null else coalesce(finished_at, now()) end
		where id = $1`, id, status)
}

// SetRunSHA records the commit a run checked out.
func (d *DB) SetRunSHA(ctx context.Context, id, sha string) error {
	return d.execOne(ctx, `update runs set sha = $2 where id = $1`, id, sha)
}

// SetStepStatus records a step's status and when it started or finished.
func (d *DB) SetStepStatus(ctx context.Context, id, step, status string) error {
	return d.execOne(ctx, `update steps set status = $3,
		started_at = case when $3 = 'running' then coalesce(started_at, now()) else started_at end,
		finished_at = case when $3 in ('queued', 'running') then null else coalesce(finished_at, now()) end
		where run_id = $1 and name = $2`, id, step, status)
}

// AppendRunLog stores output of a run's step.
func (d *DB) AppendRunLog(ctx context.Context, id, step string, chunk []byte) error {
	var seq int64
	if err := d.pool.QueryRow(ctx, `insert into run_logs (run_id, step, chunk) values ($1, $2, $3) returning seq`, id, step, chunk).Scan(&seq); err != nil {
		return err
	}
	return d.trimLog(ctx, "run_logs", "run_id", "chunk", id, seq, len(chunk))
}

// How much of the output of a run, or of a job, is kept: its beginning and its
// end. A test that writes without end must not fill the disk.
const (
	keepLogHead = 2 << 20
	keepLogTail = 8 << 20
)

// trimLog drops what is too much of id's output in table and says so in its
// place. It looks after every big chunk, and now and then after a small one.
func (d *DB) trimLog(ctx context.Context, table, key, data, id string, seq int64, size int) error {
	if size < 64<<10 && seq%64 != 0 {
		return nil
	}
	_, err := d.pool.Exec(ctx, `with sized as (
			select seq, sum(length(`+data+`)) over (order by seq) as head, sum(length(`+data+`)) over (order by seq desc) as tail
			from `+table+` where `+key+` = $1
		), gone as (
			select seq from sized where head > $2 and tail > $3
		), note as (
			update `+table+` set `+data+` = $4 where seq = (select min(seq) from gone)
		) delete from `+table+` where seq in (select seq from gone) and seq > (select min(seq) from gone)`,
		id, keepLogHead, keepLogTail, []byte("\n=> too much output: the middle of it is not kept\n"))
	return err
}

func (d *DB) execOne(ctx context.Context, sql string, args ...any) error {
	tag, err := d.pool.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RequireTests reports whether a service deploys only with passing tests.
func (d *DB) RequireTests(ctx context.Context, project, service string) (bool, error) {
	var req bool
	err := d.pool.QueryRow(ctx, `select s.require_tests from services s join projects p on p.id = s.project_id
		where p.name = $1 and s.name = $2`, project, service).Scan(&req)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("service %s/%s: %w", project, service, ErrNotFound)
	}
	return req, err
}

const runColumns = `id, project, service, trigger, ref, sha, branch, pr, repo, status, created_at, finished_at`

func scanRun(row pgx.Row) (Run, error) {
	var r Run
	err := row.Scan(&r.ID, &r.Project, &r.Service, &r.Trigger, &r.Ref, &r.SHA, &r.Branch, &r.PR, &r.Repo, &r.Status,
		&r.CreatedAt, &r.FinishedAt)
	return r, err
}

// Runs lists the newest runs, of one project or ("") of all.
func (d *DB) Runs(ctx context.Context, project string, limit int) ([]Run, error) {
	rows, err := d.pool.Query(ctx, `select `+runColumns+` from runs where $1 = '' or project = $1
		order by created_at desc, id limit $2`, project, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Run, error) { return scanRun(r) })
}

// GetRun returns a run with its steps.
func (d *DB) GetRun(ctx context.Context, id string) (Run, error) {
	r, err := scanRun(d.pool.QueryRow(ctx, `select `+runColumns+` from runs where id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	rows, err := d.pool.Query(ctx, `select name, status, started_at, finished_at from steps where run_id = $1 order by position`, id)
	if err != nil {
		return r, err
	}
	r.Steps, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Step, error) {
		var s Step
		err := row.Scan(&s.Name, &s.Status, &s.StartedAt, &s.FinishedAt)
		return s, err
	})
	return r, err
}

// RunLogs returns a run's output after sequence number after, oldest first.
func (d *DB) RunLogs(ctx context.Context, id string, after int64) ([]RunLogChunk, error) {
	rows, err := d.pool.Query(ctx, `select seq, step, chunk, at from run_logs where run_id = $1 and seq > $2 order by seq limit 1000`,
		id, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (RunLogChunk, error) {
		var c RunLogChunk
		err := r.Scan(&c.Seq, &c.Step, &c.Data, &c.At)
		return c, err
	})
}

// Superseded reports whether a run on branch was a push that replaced ref,
// before ref's own push arrived. A commit can be pushed again after it was
// replaced (a force push back, then forward): each push of it is replaced once
// at most, so ref is out of date when it was replaced more often than it was
// pushed. Runs started by hand or over have no before_sha and do not count.
func (d *DB) Superseded(ctx context.Context, project, service, branch, ref string) (bool, error) {
	var stale bool
	err := d.pool.QueryRow(ctx, `select $4::text <> '' and
			count(*) filter (where before_sha = $4) > count(*) filter (where ref = $4 and before_sha <> '')
		from runs where project = $1 and service = $2 and branch = $3`, project, service, branch, ref).Scan(&stale)
	return stale, err
}

// ActiveRuns returns the ids of service's unfinished runs: of pull request pr
// (they push to their own repository), or (0) of production.
func (d *DB) ActiveRuns(ctx context.Context, project, service string, pr int) ([]string, error) {
	rows, err := d.pool.Query(ctx, `select id from runs where project = $1 and service = $2 and pr = $3
		and status in (`+activeStatuses+`)`, project, service, pr)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// InterruptRuns marks the runs left active by a server that stopped as
// interrupted: the running step interrupted, the steps after it skipped, and
// their jobs cancelled. keep are the runs of the server that asks.
func (d *DB) InterruptRuns(ctx context.Context, keep []string) ([]string, error) {
	if keep == nil {
		keep = []string{} // null would match nothing
	}
	var ids []string
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `update steps set
			status = case when status = 'running' then 'interrupted' else 'skipped' end,
			finished_at = now()
			where status in (`+activeStatuses+`) and run_id in (select id from runs where status in (`+activeStatuses+`) and id <> all($1))`, keep); err != nil {
			return err
		}
		// Jobs belong to runs only, by the checkout they use, which is named
		// after the run. The agent stops one on its next report.
		if _, err := tx.Exec(ctx, `update jobs set
			state = case when state = 'queued' then 'cancelled' else 'cancelling' end,
			finished_at = case when state = 'queued' then now() else finished_at end
			where state in ('queued', 'running')
				and regexp_replace(coalesce(spec->>'source_dir', ''), '^.*/', '') <> all($1)`, keep); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `update runs set status = 'interrupted', finished_at = now() where status in (`+activeStatuses+`)
			and id <> all($1) returning id`, keep)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	return ids, err
}

// ActiveRunCount is how many runs are queued or running, previews included.
func (d *DB) ActiveRunCount(ctx context.Context) (int, error) {
	var n int
	err := d.pool.QueryRow(ctx, `select count(*) from runs where status in (`+activeStatuses+`)`).Scan(&n)
	return n, err
}

// CutOffBefore reports whether an earlier run of the same commit was cut off
// too: perhaps it is what takes the server down.
func (d *DB) CutOffBefore(ctx context.Context, r Run) (bool, error) {
	var yes bool
	err := d.pool.QueryRow(ctx, `select exists (select 1 from runs where project = $1 and service = $2 and ref = $3
		and status = 'interrupted' and id <> $4 and created_at > now() - interval '1 day')`, r.Project, r.Service, r.Ref, r.ID).Scan(&yes)
	return yes, err
}

// Replaced reports whether r's branch has a newer run.
func (d *DB) Replaced(ctx context.Context, r Run) (bool, error) {
	var yes bool
	err := d.pool.QueryRow(ctx, `select exists (select 1 from runs where project = $1 and service = $2 and branch = $3
		and branch <> '' and created_at > $4)`, r.Project, r.Service, r.Branch, r.CreatedAt).Scan(&yes)
	return yes, err
}
