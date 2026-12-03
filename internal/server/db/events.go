package db

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// RecordEvents stores agent events; ids already stored are ignored.
func (d *DB) RecordEvents(ctx context.Context, evs []release.Event) error {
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
	return d.pool.SendBatch(ctx, batch).Close()
}
