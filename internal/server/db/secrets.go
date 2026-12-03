package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// PutSecret stores a sealed secret under name, replacing an older one.
func (d *DB) PutSecret(ctx context.Context, name string, sealed []byte) error {
	_, err := d.pool.Exec(ctx, `insert into secrets (name, sealed) values ($1, $2)
		on conflict (name) do update set sealed = excluded.sealed, updated_at = now()`, name, sealed)
	return err
}

// Secret returns the sealed secret stored under name.
func (d *DB) Secret(ctx context.Context, name string) ([]byte, error) {
	var b []byte
	err := d.pool.QueryRow(ctx, "select sealed from secrets where name = $1", name).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("secret %s: %w", name, ErrNotFound)
	}
	return b, err
}
