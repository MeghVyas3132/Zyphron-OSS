package db

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Adopt records a container Zyphron did not create as part of project. Its id
// and spec are filled in from the agent's first report.
func (d *DB) Adopt(ctx context.Context, project string, a plan.Adopted) error {
	tag, err := d.pool.Exec(ctx, `insert into adopted (project_id, name, compose_project, compose_service, memory_mb, cpus, restart)
		select id, $2, $3, $4, $5, $6, $7 from projects where name = $1`,
		project, a.Name, a.ComposeProject, a.ComposeService, a.MemoryMB, a.CPUs, a.Restart)
	if pgCode(err) == "23505" {
		return fmt.Errorf("adopted container %s: %w", a.Name, ErrExists)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("project %s: %w", project, ErrNotFound)
	}
	return nil
}

// ListAdopted returns a project's adopted containers ("" for all), by name.
func (d *DB) ListAdopted(ctx context.Context, project string) ([]plan.Adopted, error) {
	rows, err := d.pool.Query(ctx, `select p.name, a.name, a.container_id, a.compose_project, a.compose_service,
			a.memory_mb, a.cpus, a.restart, a.spec, a.spec_sealed
		from adopted a join projects p on p.id = a.project_id
		where $1 = '' or p.name = $1 order by a.name`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []plan.Adopted
	for rows.Next() {
		var a plan.Adopted
		var spec, sealed []byte
		if err := rows.Scan(&a.Project, &a.Name, &a.ID, &a.ComposeProject, &a.ComposeService, &a.MemoryMB, &a.CPUs, &a.Restart, &spec, &sealed); err != nil {
			return nil, err
		}
		if spec == nil && sealed != nil {
			if d.box == nil {
				return nil, fmt.Errorf("adopted %s: its spec is sealed and the server has no master key (--master-key-file)", a.Name)
			}
			if spec, err = d.box.Open(sealed); err != nil {
				return nil, fmt.Errorf("adopted %s spec: %w", a.Name, err)
			}
		}
		if spec != nil {
			a.Spec = &plan.AdoptedSpec{}
			if err := json.Unmarshal(spec, a.Spec); err != nil {
				return nil, fmt.Errorf("adopted %s spec: %w", a.Name, err)
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// RecordAdopted stores the id and spec of adopted containers reported for the
// first time; it never replaces a recorded spec. changed reports whether any
// was recorded (the plan then carries the spec for drift checks). SealStored
// seals it.
func (d *DB) RecordAdopted(ctx context.Context, seen map[string]plan.ObservedAdopted) (changed bool, err error) {
	for name, o := range seen {
		spec, err := json.Marshal(o.Spec)
		if err != nil {
			return changed, err
		}
		// Compose labels found on it fill those not given at adoption: they
		// find the container again if it is ever recreated.
		tag, err := d.pool.Exec(ctx, `update adopted set container_id = $2, spec = $3,
				compose_project = case when compose_project = '' then $4 else compose_project end,
				compose_service = case when compose_service = '' then $5 else compose_service end
			where name = $1 and spec is null and spec_sealed is null`, name, o.ID, spec, o.ComposeProject, o.ComposeService)
		if err != nil {
			return changed, err
		}
		changed = changed || tag.RowsAffected() > 0
	}
	return changed, nil
}

// ForgetAdopted stops managing an adopted container. The container itself is
// left exactly as it is.
func (d *DB) ForgetAdopted(ctx context.Context, project, name string) error {
	err := d.execOne(ctx, `delete from adopted a using projects p where p.id = a.project_id and p.name = $1 and a.name = $2`, project, name)
	if err != nil {
		return fmt.Errorf("adopted container %s/%s: %w", project, name, err)
	}
	return nil
}
