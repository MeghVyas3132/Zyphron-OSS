package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// Session lifetimes: a session ends after SessionIdle without a request, and
// after SessionMax however much it is used.
const (
	SessionIdle = 7 * 24 * time.Hour
	SessionMax  = 30 * 24 * time.Hour
)

// Passkey is one of the owner's login credentials.
type Passkey struct {
	ID         []byte
	Name       string
	Credential []byte // webauthn.Credential as JSON
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

func newSecret() (plain string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	plain = base64.RawURLEncoding.EncodeToString(b)
	return plain, hashSecret(plain), nil
}

func hashSecret(plain string) []byte {
	sum := sha256.Sum256([]byte(plain))
	return sum[:]
}

// CreatePasskeyLink returns the token of a link that adds one passkey within ttl.
func (d *DB) CreatePasskeyLink(ctx context.Context, ttl time.Duration) (string, error) {
	plain, hash, err := newSecret()
	if err != nil {
		return "", err
	}
	if _, err := d.pool.Exec(ctx, `delete from passkey_links where expires_at < now()`); err != nil {
		return "", err
	}
	_, err = d.pool.Exec(ctx, `insert into passkey_links (hash, expires_at) values ($1, $2)`, hash, time.Now().Add(ttl))
	return plain, err
}

// PasskeyLinkValid reports whether a link can still add a passkey.
func (d *DB) PasskeyLinkValid(ctx context.Context, token string) (bool, error) {
	var ok bool
	err := d.pool.QueryRow(ctx, `select exists (select 1 from passkey_links where hash = $1 and expires_at > now())`,
		hashSecret(token)).Scan(&ok)
	return ok, err
}

// AddPasskey stores a passkey. With a link token it uses the link up in the
// same transaction: a link adds one passkey, once.
func (d *DB) AddPasskey(ctx context.Context, p Passkey, linkToken string) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if linkToken != "" {
			tag, err := tx.Exec(ctx, `delete from passkey_links where hash = $1 and expires_at > now()`, hashSecret(linkToken))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return fmt.Errorf("passkey link: %w", ErrNotFound)
			}
		}
		_, err := tx.Exec(ctx, `insert into passkeys (id, name, credential) values ($1, $2, $3)`, p.ID, p.Name, p.Credential)
		if pgCode(err) == "23505" {
			return fmt.Errorf("passkey: %w", ErrExists)
		}
		return err
	})
}

// Passkeys returns the owner's passkeys, oldest first.
func (d *DB) Passkeys(ctx context.Context) ([]Passkey, error) {
	rows, err := d.pool.Query(ctx, `select id, name, credential, created_at, last_used_at from passkeys order by created_at, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Passkey, error) {
		var p Passkey
		err := r.Scan(&p.ID, &p.Name, &p.Credential, &p.CreatedAt, &p.LastUsedAt)
		return p, err
	})
}

// ErrLastPasskey refuses to remove the only passkey.
var ErrLastPasskey = errors.New("this is the only passkey: add another before removing it")

// RemovePasskey deletes a passkey and logs out the sessions it opened.
func (d *DB) RemovePasskey(ctx context.Context, id []byte) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		// The lock makes two removals at once see each other.
		if _, err := tx.Exec(ctx, `lock table passkeys in share row exclusive mode`); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `select count(*) from passkeys where id <> $1`, id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrLastPasskey
		}
		tag, err := tx.Exec(ctx, `delete from passkeys where id = $1`, id)
		if err == nil && tag.RowsAffected() == 0 {
			return fmt.Errorf("passkey: %w", ErrNotFound)
		}
		return err
	})
}

// OpenSession records a login with passkey id (credential is its state after
// it) and returns the session's cookie value.
func (d *DB) OpenSession(ctx context.Context, id, credential []byte) (string, error) {
	plain, hash, err := newSecret()
	if err != nil {
		return "", err
	}
	return plain, pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `update passkeys set credential = $2, last_used_at = now() where id = $1`, id, credential)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("passkey: %w", ErrNotFound)
		}
		if _, err := tx.Exec(ctx, `delete from sessions where seen_at < $1 or created_at < $2`,
			time.Now().Add(-SessionIdle), time.Now().Add(-SessionMax)); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `insert into sessions (hash, passkey) values ($1, $2)`, hash, id)
		return err
	})
}

// SessionValid reports whether a cookie is a live session, and keeps it alive.
func (d *DB) SessionValid(ctx context.Context, cookie string) (bool, error) {
	var seen time.Time
	hash := hashSecret(cookie)
	err := d.pool.QueryRow(ctx, `select seen_at from sessions where hash = $1 and seen_at > $2 and created_at > $3`,
		hash, time.Now().Add(-SessionIdle), time.Now().Add(-SessionMax)).Scan(&seen)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if time.Since(seen) > time.Hour {
		_, err = d.pool.Exec(ctx, `update sessions set seen_at = now() where hash = $1`, hash)
	}
	return true, err
}

// CloseSession logs one session out.
func (d *DB) CloseSession(ctx context.Context, cookie string) error {
	_, err := d.pool.Exec(ctx, `delete from sessions where hash = $1`, hashSecret(cookie))
	return err
}

// CloseOtherSessions logs out every session but this one.
func (d *DB) CloseOtherSessions(ctx context.Context, cookie string) (int64, error) {
	tag, err := d.pool.Exec(ctx, `delete from sessions where hash <> $1`, hashSecret(cookie))
	return tag.RowsAffected(), err
}

// EventFilter narrows RecentEvents; zero fields do not.
type EventFilter struct {
	Service string // "<project>-<service>"
	Release string
	Before  int64  // events older than this seq
	Kinds   string // "releases" or "problems"
	Limit   int
}

// problemKinds matches everything that needed, or may need, someone's attention.
const problemKinds = `(kind like 'incident.%' or kind like 'host.%' or kind like 'cert.%' or kind like 'cron.%' or kind like 'backup.%'
	or kind in ('care.gave_up', 'domain.failing', 'domain.unrouted', 'release.failed', 'release.rolled_back', 'notify.email_failed', 'github.report_failed'))`

// RecentEvents returns the newest events first.
func (d *DB) RecentEvents(ctx context.Context, f EventFilter) ([]compile.StoredEvent, error) {
	kinds := "true"
	switch f.Kinds {
	case "releases":
		kinds = "kind like 'release.%'"
	case "problems":
		kinds = problemKinds
	}
	rows, err := d.pool.Query(ctx, `select seq, id, service, release, kind, message, numbers, at, subject from events
		where ($1 = '' or service = $1) and ($2 = '' or release = $2) and ($3 = 0 or seq < $3) and `+kinds+`
		order by seq desc limit $4`, f.Service, f.Release, f.Before, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanEvent)
}

// openProblems selects the newest event of each problem that has not been
// reported resolved. One that is over when it is reported (an OOM kill)
// counts for a day.
const openProblems = `select * from (
		select distinct on (service, problem, subject) * from (
			select *, case kind when 'incident.stable_recovered' then 'incident.stable_unhealthy'
				else regexp_replace(kind, '\.resolved$', '') end as problem
			from events
			where kind like 'incident.%' or kind like 'host.%' or kind like 'cert.%' or kind like 'cron.%' or kind like 'backup.%'
		) e order by service, problem, subject, seq desc
	) newest
	where kind not like '%.resolved' and kind <> 'incident.stable_recovered'
		and (at > now() - interval '1 day' or not (kind in ('incident.oom', 'cron.skipped') or kind like 'cert.%'))`

// OpenProblems returns the problems there are now, newest first. Sites down are
// not here: the watcher's last heartbeat says which are.
func (d *DB) OpenProblems(ctx context.Context) ([]compile.StoredEvent, error) {
	rows, err := d.pool.Query(ctx, `select seq, id, service, release, kind, message, numbers, at, subject from (`+openProblems+`) p
		where problem <> 'incident.site_down' order by seq desc`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanEvent)
}

// IncidentEvents returns the events incidents and reports are made of, since a
// time, oldest first: problems, what Zyphron did about them, and releases. A
// problem that is still open is there however old it is.
func (d *DB) IncidentEvents(ctx context.Context, since time.Time) ([]compile.StoredEvent, error) {
	rows, err := d.pool.Query(ctx, `select seq, id, service, release, kind, message, numbers, at, subject from events
		where at >= $1 and (`+problemKinds+` or kind like 'care.%' or kind like 'drill.%' or kind like '%.resolved'
			or kind in ('release.started', 'release.promoted', 'resource.raised', 'incident.stable_recovered'))
			or seq in (select seq from (`+openProblems+`) p)
		order by seq`, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanEvent)
}

// Turns are the events since from that are worth a mark on a day: how releases
// ended, problems, and what was done about them. Oldest first.
func (d *DB) Turns(ctx context.Context, from time.Time) ([]compile.StoredEvent, error) {
	rows, err := d.pool.Query(ctx, `select seq, id, service, release, kind, message, numbers, at, subject from events
		where at >= $1 and service <> '' and kind not like '%.resolved' and kind <> 'incident.stable_recovered'
			and (kind like 'incident.%' or kind in ('release.promoted', 'release.rolled_back', 'release.failed', 'resource.raised', 'care.restarted'))
		order by seq desc limit 2000`, from)
	if err != nil {
		return nil, err
	}
	evs, err := pgx.CollectRows(rows, scanEvent)
	slices.Reverse(evs)
	return evs, err
}

// How long history is kept.
const (
	KeepEvents = 90 * 24 * time.Hour
	KeepLogs   = 30 * 24 * time.Hour // the output of runs and jobs
	KeepAudit  = 365 * 24 * time.Hour
	KeepPlans  = 200 // plan revisions, whatever their age
)

// Prune deletes history past its time and returns how many rows went. A
// problem that is still open keeps its event however old it is.
func (d *DB) Prune(ctx context.Context, now time.Time) (int64, error) {
	var n int64
	for _, q := range []struct {
		sql string
		arg any
	}{
		{`delete from events where at < $1 and seq not in (select seq from (` + openProblems + `) p)`, now.Add(-KeepEvents)},
		{`delete from run_logs where at < $1`, now.Add(-KeepLogs)},
		{`delete from runs where created_at < $1 and status not in (` + activeStatuses + `)`, now.Add(-KeepEvents)},
		{`delete from jobs where finished_at < $1`, now.Add(-KeepLogs)}, // with their logs
		{`delete from metrics_minute where at < $1`, now.Add(-KeepMinutes)},
		{`delete from metrics_hour where at < $1`, now.Add(-KeepHours)},
		{`delete from audit_log where at < $1`, now.Add(-KeepAudit)},
		{`delete from plan_revisions where revision <= (select max(revision) from plan_revisions) - $1`, KeepPlans},
	} {
		tag, err := d.pool.Exec(ctx, q.sql, q.arg)
		if err != nil {
			return n, fmt.Errorf("prune: %w", err)
		}
		n += tag.RowsAffected()
	}
	return n, nil
}

func scanEvent(r pgx.CollectableRow) (compile.StoredEvent, error) {
	var e compile.StoredEvent
	var nums []byte
	if err := r.Scan(&e.Seq, &e.ID, &e.Service, &e.Release, &e.Kind, &e.Message, &nums, &e.At, &e.Subject); err != nil {
		return e, err
	}
	if nums != nil {
		return e, json.Unmarshal(nums, &e.Numbers)
	}
	return e, nil
}

// WatchHeartbeat is the outside-in watcher's last heartbeat (nil before the first).
func (d *DB) WatchHeartbeat(ctx context.Context) ([]byte, time.Time, error) {
	var body []byte
	var at time.Time
	err := d.pool.QueryRow(ctx, `select body, received_at from watch_heartbeats where id = 1`).Scan(&body, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, at, nil
	}
	return body, at, err
}

// ChangeMark changes whenever something the dashboard shows does (logs and
// the agent's readings apart).
func (d *DB) ChangeMark(ctx context.Context) (string, error) {
	var s string
	err := d.pool.QueryRow(ctx, `select concat_ws('|',
		(select max(seq) from events), (select max(revision) from plan_revisions),
		(select max(greatest(created_at, finished_at)) from runs), (select max(greatest(started_at, finished_at)) from steps),
		(select string_agg(host || status, ',' order by host) from routes), (select count(*) from projects),
		(select reported_at < now() - interval '3 minutes' from agent_status where id = 1))`).Scan(&s)
	return s, err
}
