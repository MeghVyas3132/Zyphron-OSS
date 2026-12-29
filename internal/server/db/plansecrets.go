package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// planSecrets is the part of a plan that holds the apps' secrets.
type planSecrets struct {
	Env     map[string]map[string]string `json:"env,omitempty"`     // by "<service>/stable" and "<service>/candidate"
	Adopted map[string][]string          `json:"adopted,omitempty"` // by container
}

// versions are p's service versions by their key in planSecrets.
func versions(p plan.Plan) map[string]*plan.Version {
	out := map[string]*plan.Version{}
	for _, s := range p.Services {
		if s.Stable != nil {
			out[s.ID()+"/stable"] = s.Stable
		}
		if s.Candidate != nil {
			out[s.ID()+"/candidate"] = s.Candidate
		}
	}
	return out
}

// encodePlan is a plan as it is stored: its body and, sealed apart, the
// environment of services and adopted containers. The containers of the owner's
// own plan file keep theirs in the body: only a stored plan holds it, so a server
// from before env_sealed, switched back to, would lose it.
func (d *DB) encodePlan(p plan.Plan, seal bool) (body, sealed []byte, err error) {
	if body, err = json.Marshal(p); err != nil || !seal || d.box == nil {
		return body, nil, err
	}
	var bare plan.Plan // a copy: the caller's plan keeps its environment
	if err := json.Unmarshal(body, &bare); err != nil {
		return nil, nil, err
	}
	sec := planSecrets{Env: map[string]map[string]string{}, Adopted: map[string][]string{}}
	for k, v := range versions(bare) {
		if len(v.Container.Env) > 0 {
			sec.Env[k], v.Container.Env = maps.Clone(v.Container.Env), nil
		}
	}
	for _, a := range bare.Adopted {
		if a.Spec != nil && len(a.Spec.Env) > 0 {
			sec.Adopted[a.Name], a.Spec.Env = slices.Clone(a.Spec.Env), nil
		}
	}
	if len(sec.Env)+len(sec.Adopted) == 0 {
		return body, nil, nil
	}
	if body, err = json.Marshal(bare); err != nil {
		return nil, nil, err
	}
	b, err := json.Marshal(sec)
	if err != nil {
		return nil, nil, err
	}
	sealed, err = d.box.Seal(b)
	return body, sealed, err
}

// decodePlan reverses encodePlan.
func (d *DB) decodePlan(body, sealed []byte) (plan.Plan, error) {
	var p plan.Plan
	if err := json.Unmarshal(body, &p); err != nil {
		return plan.Plan{}, fmt.Errorf("decode stored plan: %w", err)
	}
	if sealed == nil {
		return p, nil
	}
	if d.box == nil {
		return plan.Plan{}, errors.New("the stored plan's environment is sealed and the server has no master key (--master-key-file)")
	}
	b, err := d.box.Open(sealed)
	if err != nil {
		return plan.Plan{}, fmt.Errorf("the stored plan's environment: %w", err)
	}
	var sec planSecrets
	if err := json.Unmarshal(b, &sec); err != nil {
		return plan.Plan{}, fmt.Errorf("the stored plan's environment: %w", err)
	}
	for k, v := range versions(p) {
		if env := sec.Env[k]; env != nil {
			v.Container.Env = env
		}
	}
	for _, a := range p.Adopted {
		if env := sec.Adopted[a.Name]; env != nil && a.Spec != nil {
			a.Spec.Env = env
		}
	}
	return p, nil
}

// selfReleasing reports whether Zyphron's own server is being released. Its
// previous version may then read what this one stores, and take over again: until
// the release ends, plans are stored as it knows them.
func selfReleasing(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (bool, error) {
	var yes bool
	err := q.QueryRow(ctx, `select exists (select 1 from releases r join services s on s.id = r.service_id
		join projects p on p.id = s.project_id where p.name = $1 and s.name = $2 and r.status = 'releasing')`,
		compile.SelfProject, compile.SelfService).Scan(&yes)
	return yes, err
}

// SealStored seals the environment that stored plans and adopted containers
// hold in the clear: from before the server did, or had a master key, or while
// it was being released. It returns how many rows it sealed.
func (d *DB) SealStored(ctx context.Context) (int, error) {
	if d.box == nil {
		return 0, nil
	}
	if busy, err := selfReleasing(ctx, d.pool); err != nil || busy {
		return 0, err
	}
	rows, err := d.pool.Query(ctx, `select revision from plan_revisions where env_sealed is null
		and (jsonb_path_exists(body, '$.services[*].stable.container.env') or jsonb_path_exists(body, '$.services[*].candidate.container.env')
			or jsonb_path_exists(body, '$.adopted[*].spec.env')) order by revision`)
	if err != nil {
		return 0, err
	}
	revs, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, rev := range revs {
		var body []byte
		err := d.pool.QueryRow(ctx, `select body from plan_revisions where revision = $1`, rev).Scan(&body)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // past its time meanwhile
		}
		if err != nil {
			return n, err
		}
		p, err := d.decodePlan(body, nil)
		if err != nil {
			return n, fmt.Errorf("revision %d: %w", rev, err)
		}
		body, sealed, err := d.encodePlan(p, true)
		if err != nil {
			return n, err
		}
		if _, err := d.pool.Exec(ctx, `update plan_revisions set body = $2, env_sealed = $3 where revision = $1`, rev, body, sealed); err != nil {
			return n, err
		}
		n++
	}
	specs, err := d.pool.Query(ctx, `select id, spec from adopted where spec is not null`)
	if err != nil {
		return n, err
	}
	type row struct {
		id   int64
		spec []byte
	}
	todo, err := pgx.CollectRows(specs, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.spec)
	})
	if err != nil {
		return n, err
	}
	for _, x := range todo {
		sealed, err := d.box.Seal(x.spec)
		if err != nil {
			return n, err
		}
		if _, err := d.pool.Exec(ctx, `update adopted set spec = null, spec_sealed = $2 where id = $1 and spec is not null`, x.id, sealed); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
