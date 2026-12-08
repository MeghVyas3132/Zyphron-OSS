package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Token kinds.
const (
	KindOwner = "owner"
	KindAgent = "agent"
	KindWatch = "watch" // the outside-in watcher: heartbeats and targets only
)

// CreateToken issues a new random token of kind and stores only its SHA-256.
// The plain token is returned once and never again.
func (d *DB) CreateToken(ctx context.Context, kind string) (string, error) {
	if kind != KindOwner && kind != KindAgent && kind != KindWatch {
		return "", fmt.Errorf("unknown token kind %q", kind)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	plain := "zy_" + kind + "_" + base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(plain))
	if _, err := d.pool.Exec(ctx, "insert into tokens(kind, hash) values ($1, $2)", kind, sum[:]); err != nil {
		return "", fmt.Errorf("store token: %w", err)
	}
	return plain, nil
}

// CheckToken reports whether plain is a live token of kind. Lookup is by hash,
// so comparison time does not depend on how much of the token matches.
func (d *DB) CheckToken(ctx context.Context, plain, kind string) (bool, error) {
	sum := sha256.Sum256([]byte(plain))
	var ok bool
	err := d.pool.QueryRow(ctx,
		"select true from tokens where hash = $1 and kind = $2 and revoked_at is null", sum[:], kind).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return ok, err
}

// RevokeToken disables a token.
func (d *DB) RevokeToken(ctx context.Context, plain string) error {
	sum := sha256.Sum256([]byte(plain))
	_, err := d.pool.Exec(ctx, "update tokens set revoked_at = now() where hash = $1 and revoked_at is null", sum[:])
	return err
}

// RecordAgentStatus stores the agent's latest report (by when it was observed).
func (d *DB) RecordAgentStatus(ctx context.Context, s plan.Status) error {
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Reports are sent concurrently and can arrive out of order: one observed
	// before the stored report still shows the agent is alive, but does not
	// replace it.
	_, err = d.pool.Exec(ctx, `insert into agent_status(id, revision, body, reported_at) values (1, $1, $2, now())
		on conflict (id) do update set reported_at = now(),
			revision = case when coalesce((agent_status.body->>'observed_at')::timestamptz <= $3, true) then excluded.revision else agent_status.revision end,
			body = case when coalesce((agent_status.body->>'observed_at')::timestamptz <= $3, true) then excluded.body else agent_status.body end`,
		s.Revision, body, s.ObservedAt)
	return err
}

// AgentStatus returns the agent's latest report.
func (d *DB) AgentStatus(ctx context.Context) (plan.Status, error) {
	var body []byte
	if err := d.pool.QueryRow(ctx, "select body from agent_status where id = 1").Scan(&body); err != nil {
		return plan.Status{}, err
	}
	var s plan.Status
	return s, json.Unmarshal(body, &s)
}

// Audit records an action by a human or by Zyphron itself.
func (d *DB) Audit(ctx context.Context, actor, action string, detail any) error {
	body, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = d.pool.Exec(ctx, "insert into audit_log(actor, action, detail) values ($1, $2, $3)", actor, action, body)
	return err
}

// AgentLastSeen is when the agent last reported; ever is false before its first report.
func (d *DB) AgentLastSeen(ctx context.Context) (time.Time, bool, error) {
	return d.lastSeen(ctx, "select reported_at from agent_status where id = 1")
}

// WatchLastSeen is the outside-in watcher's last heartbeat; ever is false
// before the first.
func (d *DB) WatchLastSeen(ctx context.Context) (time.Time, bool, error) {
	return d.lastSeen(ctx, "select received_at from watch_heartbeats where id = 1")
}

// SwapWatchHeartbeat stores the watcher's latest heartbeat (its probe
// results) and returns the one it replaced (nil before the first). The old
// row is locked, so two heartbeats at once each see the other's or the older.
func (d *DB) SwapWatchHeartbeat(ctx context.Context, body []byte) ([]byte, error) {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after commit
	var prev []byte
	err = tx.QueryRow(ctx, "select body::text from watch_heartbeats where id = 1 for update").Scan(&prev)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `insert into watch_heartbeats(id, body, received_at) values (1, $1, now())
		on conflict (id) do update set body = excluded.body, received_at = now()`, body); err != nil {
		return nil, err
	}
	return prev, tx.Commit(ctx)
}

func (d *DB) lastSeen(ctx context.Context, q string) (time.Time, bool, error) {
	var at time.Time
	err := d.pool.QueryRow(ctx, q).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at, err == nil, err
}
