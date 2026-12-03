package db

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// outcomes maps the event kinds that end a release to its status.
var outcomes = map[string]string{
	release.KindPromoted:   StatusPromoted,
	release.KindRolledBack: StatusRolledBack,
	release.KindFailed:     StatusFailed,
}

// RecordEvents stores agent events (ids already stored are ignored) and moves
// releases that the events finish to their outcome.
func (d *DB) RecordEvents(ctx context.Context, evs []release.Event) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if err := insertEvents(ctx, tx, evs); err != nil {
			return err
		}
		for _, e := range evs {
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
}

func insertEvents(ctx context.Context, tx pgx.Tx, evs []release.Event) error {
	batch := &pgx.Batch{}
	for _, e := range evs {
		var nums []byte
		if len(e.Numbers) > 0 {
			b, err := json.Marshal(e.Numbers)
			if err != nil {
				return err
			}
			nums = b
		}
		batch.Queue(`insert into events (id, service, release, kind, message, numbers, at)
			values ($1, $2, $3, $4, $5, $6, $7) on conflict (id) do nothing`,
			e.ID, e.Service, e.Release, e.Kind, e.Message, nums, e.At)
	}
	return tx.SendBatch(ctx, batch).Close()
}
