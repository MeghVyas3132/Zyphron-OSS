package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/domains"
)

// ErrDomainTaken is returned when a host belongs to another project.
var ErrDomainTaken = errors.New("domain belongs to another project")

// AddDomain adds a custom domain (normalized by the caller) to a project's
// service; service "" is the one with the bare project name (compile's barer), or
// that will have it. The domain starts pending and is routed once verified.
func (d *DB) AddDomain(ctx context.Context, project, service, host string) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		var sid int64
		var port int
		q := `select s.id, s.port from services s join projects p on p.id = s.project_id
			where p.name = $1 and s.name = $2`
		args := []any{project, service}
		if service == "" {
			q = `select s.id, s.port from services s join projects p on p.id = s.project_id
				cross join lateral (select count(*) filter (where status = 'promoted') > 0 as live,
					count(*) filter (where status = 'releasing') > 0 as releasing from releases where service_id = s.id) r
				where p.name = $1 and s.port > 0 and s.preview_pr is null
				order by coalesce(s.id = p.main_service, false) and (r.live or r.releasing) desc, r.live desc, r.releasing desc, s.id limit 1`
			args = args[:1]
		}
		err := tx.QueryRow(ctx, q, args...).Scan(&sid, &port)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("service %s/%s (with a port): %w", project, service, ErrNotFound)
		}
		if err != nil {
			return err
		}
		if port == 0 {
			return fmt.Errorf("%w: service %s/%s has no port, so nothing to route a domain to", compile.ErrInvalid, project, service)
		}
		var owner string
		err = tx.QueryRow(ctx, `select p.name from routes r join services s on s.id = r.service_id
			join projects p on p.id = s.project_id where r.host = $1`, host).Scan(&owner)
		switch {
		case err == nil && owner == project:
			return fmt.Errorf("domain %s: %w", host, ErrExists)
		case err == nil:
			return fmt.Errorf("%s: %w %s", host, ErrDomainTaken, owner)
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		_, err = tx.Exec(ctx, `insert into routes (service_id, host) values ($1, $2)`, sid, host)
		if pgCode(err) == "23505" { // added concurrently
			return fmt.Errorf("%s: %w", host, ErrDomainTaken)
		}
		return err
	})
}

const domainColumns = `r.host, p.name, s.name, r.status, r.why, p.cloudflare_proxied, r.checked_at, r.failing_since, coalesce(p.subdomain, p.name)
	from routes r join services s on s.id = r.service_id join projects p on p.id = s.project_id`

// ListDomains returns a project's custom domains by host.
func (d *DB) ListDomains(ctx context.Context, project string) ([]domains.Domain, error) {
	return d.queryDomains(ctx, `select `+domainColumns+` where p.name = $1 order by r.host`, project)
}

// Domains returns every custom domain, for the poller.
func (d *DB) Domains(ctx context.Context) ([]domains.Domain, error) {
	return d.queryDomains(ctx, `select `+domainColumns+` order by r.host`)
}

func (d *DB) queryDomains(ctx context.Context, q string, args ...any) ([]domains.Domain, error) {
	rows, err := d.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domains.Domain, error) {
		var x domains.Domain
		var checked, failing *time.Time
		err := row.Scan(&x.Host, &x.Project, &x.Service, &x.Status, &x.Why, &x.Proxied, &checked, &failing, &x.Label)
		if checked != nil {
			x.CheckedAt = checked.UTC()
		}
		if failing != nil {
			x.FailingSince = failing.UTC()
		}
		return x, err
	})
}

// SetDomainStatus records a check. failing_since is set when a domain starts
// failing and kept while it keeps failing.
func (d *DB) SetDomainStatus(ctx context.Context, host, status, why string, at time.Time) error {
	return d.execOne(ctx, `update routes set status = $2, why = $3, checked_at = $4,
		failing_since = case when $2 = 'failing' then coalesce(failing_since, $4) else null end
		where host = $1`, host, status, why, at)
}

// RemoveDomain removes one of a project's custom domains.
func (d *DB) RemoveDomain(ctx context.Context, project, host string) error {
	err := d.execOne(ctx, `delete from routes r using services s, projects p
		where s.id = r.service_id and p.id = s.project_id and p.name = $1 and r.host = $2`, project, host)
	if err != nil {
		return fmt.Errorf("domain %s of %s: %w", host, project, err)
	}
	return nil
}

// SetCloudflare records whether project is behind Cloudflare's proxy.
func (d *DB) SetCloudflare(ctx context.Context, project string, on bool) error {
	tag, err := d.pool.Exec(ctx, "update projects set cloudflare_proxied = $2 where name = $1", project, on)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("project %s: %w", project, ErrNotFound)
	}
	return nil
}

// SetStatusPage makes the project's status page public, or takes it away.
func (d *DB) SetStatusPage(ctx context.Context, project string, on bool) error {
	tag, err := d.pool.Exec(ctx, "update projects set status_page = $2 where name = $1", project, on)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("project %s: %w", project, ErrNotFound)
	}
	return nil
}

// StatusSince says since when each service of a project with a status page has
// run; ok is false when it has none, or is not there.
func (d *DB) StatusSince(ctx context.Context, project string) (since map[string]time.Time, ok bool, err error) {
	if ok, err = d.StatusPage(ctx, project); err != nil || !ok {
		return nil, false, err
	}
	rows, err := d.pool.Query(ctx, `select s.name, min(r.finished_at) from services s join projects p on p.id = s.project_id
		join releases r on r.service_id = s.id where p.name = $1 and r.status = 'promoted' and r.finished_at is not null group by s.name`, project)
	if err != nil {
		return nil, false, err
	}
	since = map[string]time.Time{}
	var name string
	var at time.Time
	_, err = pgx.ForEachRow(rows, []any{&name, &at}, func() error { since[name] = at; return nil })
	return since, true, err
}

// StatusPage reports whether project has one.
func (d *DB) StatusPage(ctx context.Context, project string) (bool, error) {
	var on bool
	err := d.pool.QueryRow(ctx, "select coalesce((select status_page from projects where name = $1), false)", project).Scan(&on)
	return on, err
}

// CloudflareOn reports whether project is behind Cloudflare's proxy.
func (d *DB) CloudflareOn(ctx context.Context, project string) (bool, error) {
	var on bool
	err := d.pool.QueryRow(ctx, "select cloudflare_proxied from projects where name = $1", project).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("project %s: %w", project, ErrNotFound)
	}
	return on, err
}
