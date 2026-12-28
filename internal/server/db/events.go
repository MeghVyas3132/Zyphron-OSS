package db

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// outcomes maps the event kinds that end a release to its status.
var outcomes = map[string]string{
	release.KindPromoted:   StatusPromoted,
	release.KindRolledBack: StatusRolledBack,
	release.KindFailed:     StatusFailed,
}

// RecordEvents stores agent events (ids already stored are ignored), moves
// releases that the events finish to their outcome, and returns the events that
// were new.
func (d *DB) RecordEvents(ctx context.Context, evs []release.Event) ([]release.Event, error) {
	var fresh []release.Event
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		var err error
		if fresh, err = insertEvents(ctx, tx, evs); err != nil {
			return err
		}
		for _, e := range fresh {
			status, ok := outcomes[e.Kind]
			if !ok || e.Release == "" {
				continue
			}
			summary, err := json.Marshal(map[string]any{"message": e.Message, "numbers": e.Numbers, "at": e.At})
			if err != nil {
				return err
			}
			if err := finishRelease(ctx, tx, e.Release, status, summary); err != nil {
				return err
			}
		}
		return nil
	})
	return fresh, err
}

// eventsLock serialises event writers until they commit, so seqs become
// visible in order: a follower paging by seq never passes a seq that a slower
// transaction fills in later.
const eventsLock = 0x7a79_6576 // "zyev"

func insertEvents(ctx context.Context, tx pgx.Tx, evs []release.Event) ([]release.Event, error) {
	if len(evs) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock($1)`, eventsLock); err != nil {
		return nil, err
	}
	var fresh []release.Event
	for _, e := range evs {
		// Text from outside (a cron job's output) can hold a NUL, which Postgres
		// refuses; the agent would send the same events again for ever.
		for _, s := range []*string{&e.ID, &e.Service, &e.Release, &e.Kind, &e.Message, &e.Subject} {
			*s = strings.ReplaceAll(*s, "\x00", "")
		}
		var nums []byte
		if len(e.Numbers) > 0 {
			b, err := json.Marshal(e.Numbers)
			if err != nil {
				return nil, err
			}
			nums = b
		}
		tag, err := tx.Exec(ctx, `insert into events (id, service, release, kind, message, numbers, at, subject)
			values ($1, $2, $3, $4, $5, $6, $7, $8) on conflict (id) do nothing`,
			e.ID, e.Service, e.Release, e.Kind, e.Message, nums, e.At, e.Subject)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 1 {
			fresh = append(fresh, e)
		}
	}
	return fresh, nil
}

// ReleaseTimeline returns a release's events in order.
func (d *DB) ReleaseTimeline(ctx context.Context, service, rel string) ([]release.Event, error) {
	rows, err := d.pool.Query(ctx, `select id, service, release, kind, message, numbers, at from events
		where service = $1 and release = $2 order by at, seq limit 500`, service, rel)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (release.Event, error) {
		var e release.Event
		var nums []byte
		if err := r.Scan(&e.ID, &e.Service, &e.Release, &e.Kind, &e.Message, &nums, &e.At); err != nil {
			return e, err
		}
		if nums != nil {
			if err := json.Unmarshal(nums, &e.Numbers); err != nil {
				return e, err
			}
		}
		return e, nil
	})
}
