package db

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// Errors of the project model.
var (
	ErrExists   = compile.ErrExists
	ErrNotFound = compile.ErrNotFound
)

// Release statuses.
const (
	StatusReleasing  = "releasing"
	StatusPromoted   = "promoted"
	StatusRolledBack = "rolled_back"
	StatusFailed     = "failed"
	StatusSuperseded = "superseded" // a newer release replaced it before it finished
)

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// CreateProject adds a project; its name must be a DNS label of at most 32 characters.
func (d *DB) CreateProject(ctx context.Context, name string) error {
	return d.CreateProjectAt(ctx, name, "")
}

// CreateProjectAt adds a project that answers at subdomain ("" for its name).
func (d *DB) CreateProjectAt(ctx context.Context, name, subdomain string) error {
	_, err := d.pool.Exec(ctx, "insert into projects (name, subdomain) values ($1, nullif($2, ''))", name, subdomain)
	switch pgCode(err) {
	case "23505":
		return fmt.Errorf("project %s: %w", name, ErrExists)
	case "23514":
		return fmt.Errorf("%w: project name %q must be a lowercase DNS label of at most 32 characters", compile.ErrInvalid, name)
	}
	return err
}

// SetSubdomain changes the label a project answers at ("" for its name).
func (d *DB) SetSubdomain(ctx context.Context, project, subdomain string) error {
	err := d.execOne(ctx, "update projects set subdomain = nullif($2, '') where name = $1", project, subdomain)
	switch pgCode(err) {
	case "23505":
		return fmt.Errorf("address %s: %w", subdomain, ErrExists)
	case "23514":
		return fmt.Errorf("%w: address %q must be a lowercase DNS label of at most 32 characters", compile.ErrInvalid, subdomain)
	}
	if err != nil {
		return fmt.Errorf("project %s: %w", project, err)
	}
	return nil
}

// PutService creates or updates a service's configuration (its releases are not
// touched). Its name must be a DNS label of at most 24 characters.
func (d *DB) PutService(ctx context.Context, project string, s compile.Service) error {
	policy, err := jsonOrNil(s.Policy)
	if err != nil {
		return err
	}
	env := s.Env
	if env == nil {
		env = map[string]string{}
	}
	envJSON, sealed, err := d.sealEnv(env)
	if err != nil {
		return err
	}
	cmd, err := jsonOrNil(s.ReleaseCommand)
	if err != nil {
		return err
	}
	volumes, err := json.Marshal(s.Volumes)
	if err != nil {
		return err
	}
	if s.Volumes == nil {
		volumes = []byte("[]")
	}
	command, err := jsonOrNil(s.Command)
	if err != nil {
		return err
	}
	networks, err := json.Marshal(s.Networks)
	if err != nil {
		return err
	}
	if s.Networks == nil {
		networks = []byte("[]")
	}
	cronJSON, err := json.Marshal(s.Cron)
	if err != nil {
		return err
	}
	if s.Cron == nil {
		cronJSON = []byte("[]")
	}
	httpJSON, err := jsonOrNil(s.HTTP)
	if err != nil {
		return err
	}
	var previewPR, previewOf any // null for production services
	if s.PreviewPR != 0 {
		previewPR, previewOf = s.PreviewPR, s.PreviewOf
	}
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		var id int64
		err := tx.QueryRow(ctx, `
			insert into services (project_id, name, port, replicas, strategy, policy, env, memory_mb, cpus, health_path, release_command, require_tests,
				preview_pr, preview_of, env_sealed, max_memory_mb, volumes, command, networks, cron, http, no_heal, slo, max_replicas)
			select p.id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24 from projects p where p.name = $1
			on conflict (project_id, name) do update set port = excluded.port, port_auto = services.port_auto and excluded.port = services.port, replicas = excluded.replicas,
				strategy = excluded.strategy, policy = excluded.policy, env = excluded.env, env_sealed = excluded.env_sealed,
				memory_mb = excluded.memory_mb,
				cpus = excluded.cpus, health_path = excluded.health_path, release_command = excluded.release_command,
				require_tests = excluded.require_tests, max_memory_mb = excluded.max_memory_mb,
				volumes = excluded.volumes, command = excluded.command, networks = excluded.networks, cron = excluded.cron, http = excluded.http,
				no_heal = excluded.no_heal, slo = excluded.slo, max_replicas = excluded.max_replicas
			returning id`,
			project, s.Name, s.Port, max(s.Replicas, 1), s.Strategy, policy, envJSON, s.MemoryMB, s.CPUs, s.HealthPath, cmd,
			s.RequireTests, previewPR, previewOf, sealed, s.MaxMemoryMB, volumes, command, networks, cronJSON, httpJSON, s.NoHeal, s.SLO, s.MaxReplicas).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("project %s: %w", project, ErrNotFound)
		}
		if pgCode(err) == "23514" {
			return fmt.Errorf("%w: service %q: name must be a lowercase DNS label of at most 24 characters, not starting with pr<n>- (kept for previews); port 0-65535; replicas 1-20; memory and cpus not negative", compile.ErrInvalid, s.Name)
		}
		// Custom domains are added and verified on their own (AddDomain); setting
		// a service keeps them.
		return err
	})
}

func jsonOrNil(v any) ([]byte, error) {
	switch x := v.(type) {
	case *plan.ReleasePolicy:
		if x == nil {
			return nil, nil
		}
	case *plan.HTTPRules:
		if x == nil {
			return nil, nil
		}
	case []string:
		if len(x) == 0 {
			return nil, nil
		}
	}
	return json.Marshal(v)
}

func serviceID(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, project, service string) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `select s.id from services s join projects p on p.id = s.project_id
		where p.name = $1 and s.name = $2`, project, service).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("service %s/%s: %w", project, service, ErrNotFound)
	}
	return id, err
}

// newReleaseID returns "r" and 9 random base32 characters: a DNS label, unique
// across services.
func newReleaseID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "r" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))[:9]
}

// routedService is true of a service m that Compile gives an address.
const routedService = `m.port > 0 and m.preview_pr is null
	and exists (select 1 from releases r where r.service_id = m.id and r.status in ('promoted', 'releasing'))`

// CreateRelease makes image the service's candidate, released with strategy
// ("" for the service's own). A release still in progress is superseded; a
// pending manual action is cleared.
func (d *DB) CreateRelease(ctx context.Context, project, service, image, strategy string) (string, error) {
	id := newReleaseID()
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		sid, err := serviceID(ctx, tx, project, service)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update releases set status = 'superseded', finished_at = now()
			where service_id = $1 and status = 'releasing'`, sid); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update services set action = '' where id = $1`, sid); err != nil {
			return err
		}
		// The project's address goes to this service, unless another has it or
		// should have it (compile's barer).
		if _, err := tx.Exec(ctx, `update projects p set main_service = coalesce((select m.id from services m where m.project_id = p.id
				and `+routedService+` order by exists (select 1 from releases r where r.service_id = m.id and r.status = 'promoted') desc, m.id limit 1), s.id)
			from services s where s.id = $1 and p.id = s.project_id and s.port > 0 and s.preview_pr is null
				and not exists (select 1 from services m where m.id = p.main_service and `+routedService+`)`, sid); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `insert into releases (id, service_id, image, status, strategy) values ($1, $2, $3, 'releasing', $4)`,
			id, sid, image, strategy)
		return err
	})
	return id, err
}

// ReleaseStatus returns a release's status.
func (d *DB) ReleaseStatus(ctx context.Context, id string) (string, error) {
	var st string
	err := d.pool.QueryRow(ctx, "select status from releases where id = $1", id).Scan(&st)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("release %s: %w", id, ErrNotFound)
	}
	return st, err
}

// SetAction records a manual control for the service's release in progress and
// returns its revision (the agent applies each revision once).
func (d *DB) SetAction(ctx context.Context, project, service, action string) (int64, error) {
	var rev int64
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		sid, err := serviceID(ctx, tx, project, service)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `update services set action = $2, action_revision = nextval('action_revisions')
			where id = $1 returning action_revision`, sid, action).Scan(&rev)
	})
	return rev, err
}

// finishRelease moves a release in progress to its outcome. Events about
// releases that already finished change nothing, except a promotion of a
// superseded release: the agent promoted it before it heard of the newer one, so
// it is what serves (and the newer release goes over it).
func finishRelease(ctx context.Context, tx pgx.Tx, id, status string, summary []byte) error {
	_, err := tx.Exec(ctx, `update releases set status = $2, finished_at = now(), summary = $3
		where id = $1 and (status = 'releasing' or (status = 'superseded' and $2 = 'promoted'))`, id, status, summary)
	return err
}

// Snapshot reads the whole model for the plan compiler.
func (d *DB) Snapshot(ctx context.Context) (compile.Snapshot, error) {
	rows, err := d.pool.Query(ctx, `
		select p.name, coalesce(p.subdomain, ''), p.cloudflare_proxied, s.id, s.name, s.port, s.replicas, s.strategy, s.policy, coalesce(s.env_sealed, convert_to(s.env::text, 'UTF8')),
			s.env_sealed is not null, s.memory_mb, s.cpus, s.max_memory_mb, s.stack,
			s.health_path, s.release_command, s.action, s.action_revision, s.require_tests, s.preview_pr, s.preview_of, s.volumes, s.command, s.networks, s.cron, s.http, s.no_heal, s.slo, s.max_replicas, s.scaled, s.scaled_at, s.learn_since, s.created_at,
			coalesce((select array_agg(r.host order by r.host) from routes r where r.service_id = s.id
				and r.status in ('verified', 'failing')), '{}'),
			st.id, st.image, c.id, c.image, c.strategy, coalesce(p.main_service = s.id, false)
		from projects p
		left join services s on s.project_id = p.id
		left join lateral (select id, image from releases where service_id = s.id and status = 'promoted'
			order by finished_at desc limit 1) st on true
		left join releases c on c.service_id = s.id and c.status = 'releasing'
		order by p.id, s.id`)
	if err != nil {
		return compile.Snapshot{}, err
	}
	defer rows.Close()
	var snap compile.Snapshot
	for rows.Next() {
		var (
			proj, subdomain                                                  string
			cloudflare                                                       bool
			sid                                                              *int64
			name, strategy, health, action                                   *string
			port, replicas, memory                                           *int
			cpus, slo                                                        *float64
			maxMemory, maxReplicas, scaled                                   *int
			scaledAt, learnSince, createdAt                                  *time.Time
			stack                                                            *string
			policy, env, cmd, volumes, command, networks, cronJSON, httpJSON []byte
			envSealed, isMain                                                bool
			actionRev                                                        *int64
			requireTests, noHeal                                             *bool
			previewPR                                                        *int
			previewOf                                                        *string
			hosts                                                            []string
			stableID, stableImage, candID, candImage, candStrategy           *string
		)
		if err := rows.Scan(&proj, &subdomain, &cloudflare, &sid, &name, &port, &replicas, &strategy, &policy, &env, &envSealed, &memory, &cpus, &maxMemory, &stack,
			&health, &cmd, &action, &actionRev, &requireTests, &previewPR, &previewOf, &volumes, &command, &networks, &cronJSON, &httpJSON, &noHeal, &slo, &maxReplicas, &scaled, &scaledAt, &learnSince, &createdAt, &hosts, &stableID, &stableImage, &candID, &candImage, &candStrategy, &isMain); err != nil {
			return snap, err
		}
		if n := len(snap.Projects); n == 0 || snap.Projects[n-1].Name != proj {
			snap.Projects = append(snap.Projects, compile.Project{Name: proj, Subdomain: subdomain, Cloudflare: cloudflare})
		}
		if sid == nil {
			continue // a project with no services
		}
		s := compile.Service{Name: *name, Port: *port, Replicas: *replicas, Strategy: *strategy, MemoryMB: *memory,
			CPUs: *cpus, MaxMemoryMB: *maxMemory, Stack: *stack, HealthPath: *health, Action: *action, ActionRevision: *actionRev, RequireTests: *requireTests, NoHeal: *noHeal, SLO: *slo, MaxReplicas: *maxReplicas, Scaled: *scaled}
		if scaledAt != nil {
			s.ScaledAt = *scaledAt
		}
		if createdAt != nil {
			s.CreatedAt = *createdAt
		}
		if learnSince != nil {
			s.LearnSince = *learnSince
		}
		if previewPR != nil {
			s.PreviewPR, s.PreviewOf = *previewPR, *previewOf
		}
		if len(hosts) > 0 {
			s.Domains = hosts
		}
		if err := unmarshalNonEmpty(volumes, &s.Volumes); err != nil {
			return snap, fmt.Errorf("service %s/%s volumes: %w", proj, s.Name, err)
		}
		if err := unmarshalNonEmpty(command, &s.Command); err != nil {
			return snap, fmt.Errorf("service %s/%s command: %w", proj, s.Name, err)
		}
		if err := unmarshalNonEmpty(networks, &s.Networks); err != nil {
			return snap, fmt.Errorf("service %s/%s networks: %w", proj, s.Name, err)
		}
		if err := unmarshalNonEmpty(cronJSON, &s.Cron); err != nil {
			return snap, fmt.Errorf("service %s/%s cron: %w", proj, s.Name, err)
		}
		if httpJSON != nil {
			s.HTTP = &plan.HTTPRules{}
			if err := json.Unmarshal(httpJSON, s.HTTP); err != nil {
				return snap, fmt.Errorf("service %s/%s http: %w", proj, s.Name, err)
			}
		}
		if policy != nil {
			s.Policy = &plan.ReleasePolicy{}
			if err := json.Unmarshal(policy, s.Policy); err != nil {
				return snap, fmt.Errorf("service %s/%s policy: %w", proj, s.Name, err)
			}
		}
		if envSealed {
			if d.box == nil {
				return snap, fmt.Errorf("service %s/%s: its env is sealed and the server has no master key (--master-key-file)", proj, s.Name)
			}
			if env, err = d.box.Open(env); err != nil {
				return snap, fmt.Errorf("service %s/%s env: %w", proj, s.Name, err)
			}
		}
		if env != nil {
			if err := json.Unmarshal(env, &s.Env); err != nil {
				return snap, err
			}
		}
		if cmd != nil {
			if err := json.Unmarshal(cmd, &s.ReleaseCommand); err != nil {
				return snap, err
			}
		}
		if stableID != nil {
			s.Stable = &compile.Release{ID: *stableID, Image: *stableImage}
		}
		if candID != nil {
			s.Candidate = &compile.Release{ID: *candID, Image: *candImage, Strategy: *candStrategy}
		}
		p := &snap.Projects[len(snap.Projects)-1]
		p.Services = append(p.Services, s)
		if isMain {
			p.Main = s.Name
		}
	}
	if err := rows.Err(); err != nil {
		return snap, err
	}
	rows.Close()
	adopted, err := d.ListAdopted(ctx, "")
	if err != nil {
		return snap, err
	}
	for _, a := range adopted {
		for i := range snap.Projects {
			if snap.Projects[i].Name == a.Project {
				snap.Projects[i].Adopted = append(snap.Projects[i].Adopted, a)
			}
		}
	}
	return snap, nil
}

// Releases lists a service's releases, newest first (at most 100).
func (d *DB) Releases(ctx context.Context, project, service string) ([]compile.ReleaseRecord, error) {
	sid, err := serviceID(ctx, d.pool, project, service)
	if err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, `select id, image, strategy, status, created_at, finished_at, summary
		from releases where service_id = $1 order by created_at desc, id limit 100`, sid)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (compile.ReleaseRecord, error) {
		var rec compile.ReleaseRecord
		var summary []byte
		err := r.Scan(&rec.ID, &rec.Image, &rec.Strategy, &rec.Status, &rec.CreatedAt, &rec.FinishedAt, &summary)
		rec.Summary = summary
		return rec, err
	})
}

// EventsAfter returns up to limit events with a cursor above after, oldest first.
func (d *DB) EventsAfter(ctx context.Context, after int64, limit int) ([]compile.StoredEvent, error) {
	rows, err := d.pool.Query(ctx, `select seq, id, service, release, kind, message, numbers, at, subject
		from events where seq > $1 order by seq limit $2`, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanEvent)
}

// DeleteService removes a service with its releases, routes and previews.
func (d *DB) DeleteService(ctx context.Context, project, name string) error {
	err := d.forget(ctx, `delete from services s using projects p where p.id = s.project_id and p.name = $1
		and (s.name = $2 or s.preview_of = $2)`, `s.name = $2 or s.preview_of = $2`, project, name)
	if err != nil {
		return fmt.Errorf("service %s/%s: %w", project, name, err)
	}
	return nil
}

// DeleteProject removes a project with its services, releases and domains.
func (d *DB) DeleteProject(ctx context.Context, name string) error {
	if err := d.forget(ctx, `delete from projects where name = $1`, `true`, name); err != nil {
		return fmt.Errorf("project %s: %w", name, err)
	}
	return nil
}

// forget runs a delete together with the measurements of the project's services
// that match which: one made anew under the name starts with a clean record.
func (d *DB) forget(ctx context.Context, del, which string, args ...any) error {
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		for _, table := range []string{"metrics_minute", "metrics_hour"} {
			if _, err := tx.Exec(ctx, `delete from `+table+` where subject in (select 's/' || p.name || '-' || s.name
				from services s join projects p on p.id = s.project_id where p.name = $1 and (`+which+`))`, args...); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, del, args...)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrNotFound
		}
		return err
	})
}

// sealEnv returns the env column's value and, with a sealer, the sealed env
// (the column then holds '{}').
func (d *DB) sealEnv(env map[string]string) ([]byte, []byte, error) {
	b, err := json.Marshal(env)
	if err != nil || d.box == nil {
		return b, nil, err
	}
	sealed, err := d.box.Seal(b)
	return []byte("{}"), sealed, err
}

// SealPlainEnv seals the env of services written before the server had a
// master key and returns how many it sealed. Without a sealer it does nothing.
func (d *DB) SealPlainEnv(ctx context.Context) (int, error) {
	if d.box == nil {
		return 0, nil
	}
	rows, err := d.pool.Query(ctx, `select id, env from services where env_sealed is null and env <> '{}'::jsonb`)
	if err != nil {
		return 0, err
	}
	type plain struct {
		id  int64
		env []byte
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (plain, error) {
		var p plain
		return p, r.Scan(&p.id, &p.env)
	})
	if err != nil {
		return 0, err
	}
	for _, p := range todo {
		sealed, err := d.box.Seal(p.env)
		if err != nil {
			return 0, err
		}
		if _, err := d.pool.Exec(ctx, `update services set env = '{}', env_sealed = $2 where id = $1 and env_sealed is null`,
			p.id, sealed); err != nil {
			return 0, err
		}
	}
	return len(todo), nil
}

// SetDetected records what a service's production build detected: its stack,
// and the port it listens on when the owner left that to the build.
func (d *DB) SetDetected(ctx context.Context, project, service, stack string, port int) error {
	err := d.execOne(ctx, `update services s set stack = $3,
			port = case when s.port_auto and $4 > 0 then $4 else s.port end,
			port_auto = s.port_auto and $4 <= 0
		from projects p where s.project_id = p.id and p.name = $1 and s.name = $2`, project, service, stack, port)
	if err != nil {
		return fmt.Errorf("service %s/%s: %w", project, service, err)
	}
	return nil
}

// AutoPort leaves a service's port to its next build.
func (d *DB) AutoPort(ctx context.Context, project, service string) error {
	return d.execOne(ctx, `update services s set port_auto = true from projects p
		where s.project_id = p.id and p.name = $1 and s.name = $2`, project, service)
}

// SetMemory sets a service's memory limit (the OOM rule's raise). A service
// without its own max_memory_mb gets ceilingMB as its max, so the default
// ceiling (4x the limit the owner set) does not grow with every raise.
func (d *DB) SetMemory(ctx context.Context, project, service string, mb, ceilingMB int) error {
	tag, err := d.pool.Exec(ctx, `update services s set memory_mb = $3,
			max_memory_mb = case when s.max_memory_mb = 0 then $4 else s.max_memory_mb end
		from projects p where s.project_id = p.id and p.name = $1 and s.name = $2`, project, service, mb, ceilingMB)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("service %s/%s: %w", project, service, ErrNotFound)
	}
	return nil
}

// SetScaled records how many copies the load asks for.
func (d *DB) SetScaled(ctx context.Context, project, service string, copies int, at time.Time) error {
	return d.execOne(ctx, `update services s set scaled = $3, scaled_at = $4 from projects p
		where s.project_id = p.id and p.name = $1 and s.name = $2`, project, service, copies, at)
}

// ForgetLearned makes what a service taught before at count no longer.
func (d *DB) ForgetLearned(ctx context.Context, project, service string, at time.Time) error {
	return d.execOne(ctx, `update services s set learn_since = $3 from projects p
		where s.project_id = p.id and p.name = $1 and s.name = $2`, project, service, at)
}

// LastEventAt is when service last had an event of kind (ok false: never).
func (d *DB) LastEventAt(ctx context.Context, service, kind string) (time.Time, bool, error) {
	var at *time.Time
	if err := d.pool.QueryRow(ctx, "select max(at) from events where service = $1 and kind = $2", service, kind).Scan(&at); err != nil {
		return time.Time{}, false, err
	}
	if at == nil {
		return time.Time{}, false, nil
	}
	return *at, true, nil
}

// unmarshalNonEmpty decodes b into v unless it is empty, null or [] (v stays nil).
func unmarshalNonEmpty(b []byte, v any) error {
	switch string(b) {
	case "", "null", "[]":
		return nil
	}
	return json.Unmarshal(b, v)
}
