package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// ErrNoPlan means no plan has been stored yet.
var ErrNoPlan = errors.New("no plan stored yet")

const planChannel = "zyphron_plan"

// PutPlan validates p, stores it as the next revision and notifies waiters.
// The caller's p.Revision is ignored.
func (d *DB) PutPlan(ctx context.Context, p plan.Plan) (int64, error) {
	p.Revision = 0
	if err := p.Validate(); err != nil {
		return 0, err
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var rev int64
	if err := tx.QueryRow(ctx, "select nextval(pg_get_serial_sequence('plan_revisions','revision'))").Scan(&rev); err != nil {
		return 0, err
	}
	p.Revision = rev
	releasing, err := selfReleasing(ctx, tx)
	if err != nil {
		return 0, err
	}
	body, sealed, err := d.encodePlan(p, !releasing)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, "insert into plan_revisions(revision, body, env_sealed) values ($1, $2, $3)", rev, body, sealed); err != nil {
		return 0, fmt.Errorf("store plan: %w", err)
	}
	if _, err := tx.Exec(ctx, "select pg_notify($1, $2)", planChannel, fmt.Sprint(rev)); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return rev, nil
}

// LatestRevision returns the newest stored revision, or 0 when none is stored.
func (d *DB) LatestRevision(ctx context.Context) (int64, error) {
	var rev int64
	err := d.pool.QueryRow(ctx, "select coalesce(max(revision), 0) from plan_revisions").Scan(&rev)
	return rev, err
}

// AdvanceRevisions makes the next stored revision greater than past. It never
// moves the sequence backwards. Used when an agent holds a revision the server
// does not have (its database was reset or restored from an older backup).
func (d *DB) AdvanceRevisions(ctx context.Context, past int64) error {
	if past < 1 {
		return nil
	}
	_, err := d.pool.Exec(ctx, `select setval(pg_get_serial_sequence('plan_revisions','revision'),
		greatest($1::bigint, (select last_value from plan_revisions_revision_seq)))`, past)
	return err
}

// LatestPlan returns the newest plan, or ErrNoPlan.
func (d *DB) LatestPlan(ctx context.Context) (plan.Plan, error) {
	var body, sealed []byte
	err := d.pool.QueryRow(ctx, "select body, env_sealed from plan_revisions order by revision desc limit 1").Scan(&body, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return plan.Plan{}, ErrNoPlan
	}
	if err != nil {
		return plan.Plan{}, err
	}
	return d.decodePlan(body, sealed)
}

// WaitForPlanAfter returns the latest plan once its revision is above rev. It
// returns ok=false (and no error) when ctx ends first.
func (d *DB) WaitForPlanAfter(ctx context.Context, rev int64) (plan.Plan, bool, error) {
	newer := func() (plan.Plan, bool, error) {
		p, err := d.LatestPlan(ctx)
		if errors.Is(err, ErrNoPlan) {
			return plan.Plan{}, false, nil
		}
		if err != nil {
			return plan.Plan{}, false, err
		}
		return p, p.Revision > rev, nil
	}
	if p, ok, err := newer(); err != nil || ok {
		return p, ok, err
	}
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return plan.Plan{}, false, nil
		}
		return plan.Plan{}, false, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "listen "+planChannel); err != nil {
		return plan.Plan{}, false, err
	}
	defer conn.Exec(context.Background(), "unlisten "+planChannel) //nolint:errcheck
	// Re-check after LISTEN so a put between the first check and LISTEN is not missed.
	if p, ok, err := newer(); err != nil || ok {
		return p, ok, err
	}
	for {
		if _, err := conn.Conn().WaitForNotification(ctx); err != nil {
			if ctx.Err() != nil {
				return plan.Plan{}, false, nil
			}
			return plan.Plan{}, false, err
		}
		if p, ok, err := newer(); err != nil || ok {
			return p, ok, err
		}
	}
}
