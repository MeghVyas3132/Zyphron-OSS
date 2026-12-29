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
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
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
	return d.CreateNamedToken(ctx, kind, "")
}

// CreateNamedToken is CreateToken with what the token is for.
func (d *DB) CreateNamedToken(ctx context.Context, kind, name string) (string, error) {
	if kind != KindOwner && kind != KindAgent && kind != KindWatch {
		return "", fmt.Errorf("unknown token kind %q", kind)
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	plain := "zy_" + kind + "_" + base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(plain))
	if _, err := d.pool.Exec(ctx, "insert into tokens(kind, hash, name) values ($1, $2, $3)", kind, sum[:], name); err != nil {
		return "", fmt.Errorf("store token: %w", err)
	}
	return plain, nil
}

// CheckToken reports whether plain is a live token of kind. Lookup is by hash,
// so comparison time does not depend on how much of the token matches.
func (d *DB) CheckToken(ctx context.Context, plain, kind string) (bool, error) {
	sum := sha256.Sum256([]byte(plain))
	var id int64
	var stale bool
	err := d.pool.QueryRow(ctx, `select id, last_used_at is null or last_used_at < now() - interval '10 minutes'
		from tokens where hash = $1 and kind = $2 and revoked_at is null`, sum[:], kind).Scan(&id, &stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if stale {
		// Only for the owner to see: a failure must not lock anyone out.
		_, _ = d.pool.Exec(ctx, "update tokens set last_used_at = now() where id = $1", id)
	}
	return true, nil
}

// Token is a live token, without its secret.
type Token struct {
	ID         int64      `json:"id"`
	Kind       string     `json:"kind"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"` // to about ten minutes
}

// Tokens lists the live tokens, oldest first.
func (d *DB) Tokens(ctx context.Context) ([]Token, error) {
	rows, err := d.pool.Query(ctx, "select id, kind, name, created_at, last_used_at from tokens where revoked_at is null order by id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Token])
}

// RevokeOwnerToken disables an owner token; false: there is none with this id.
// The agent's and the outside monitor's are not touched: without theirs they
// fall silent.
func (d *DB) RevokeOwnerToken(ctx context.Context, id int64) (bool, error) {
	tag, err := d.pool.Exec(ctx, "update tokens set revoked_at = now() where id = $1 and kind = $2 and revoked_at is null", id, KindOwner)
	return tag.RowsAffected() > 0, err
}

// RevokeTokenID disables a token of any kind and returns its kind; "" when
// there is none with this id. For the owner on the server itself: whoever used
// it is refused from now on, the agent included.
func (d *DB) RevokeTokenID(ctx context.Context, id int64) (string, error) {
	var kind string
	err := d.pool.QueryRow(ctx, "update tokens set revoked_at = now() where id = $1 and revoked_at is null returning kind", id).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return kind, err
}

// RevokeToken disables a token.
func (d *DB) RevokeToken(ctx context.Context, plain string) error {
	sum := sha256.Sum256([]byte(plain))
	_, err := d.pool.Exec(ctx, "update tokens set revoked_at = now() where hash = $1 and revoked_at is null", sum[:])
	return err
}

// RecordAgentStatus stores the agent's latest report (by when it was observed),
// without the adopted containers: they come with their environment, and
// RecordAdopted keeps what is needed of them.
func (d *DB) RecordAgentStatus(ctx context.Context, s plan.Status) error {
	s.Adopted = nil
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
// results) in place of the one before (nil for the first). The old
// row is locked, so two heartbeats at once each see the other's or the older.
// events makes what is to be recorded with it from the old one, and the new events
// are returned.
func (d *DB) SwapWatchHeartbeat(ctx context.Context, body []byte, events func(prev []byte) []release.Event) ([]release.Event, error) {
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
	fresh, err := insertEvents(ctx, tx, events(prev))
	if err != nil {
		return nil, err
	}
	return fresh, tx.Commit(ctx)
}

func (d *DB) lastSeen(ctx context.Context, q string) (time.Time, bool, error) {
	var at time.Time
	err := d.pool.QueryRow(ctx, q).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return at, err == nil, err
}
