package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RepoLink is a service built from a GitHub repository's deploy branch.
type RepoLink struct {
	Project string `json:"project"`
	Service string `json:"service"`
	Repo    string `json:"repo"`
	Branch  string `json:"branch"`
}

// LinkRepo sets the repository (owner/name) and deploy branch of a service;
// an empty repo unlinks it.
func (d *DB) LinkRepo(ctx context.Context, project, service, repo, branch string) error {
	var r, b any = repo, branch
	if repo == "" {
		r, b = nil, nil
	}
	err := d.execOne(ctx, `update services s set repo = $3, deploy_branch = $4 from projects p
		where p.id = s.project_id and p.name = $1 and s.name = $2`, project, service, r, b)
	if err != nil {
		return fmt.Errorf("service %s/%s: %w", project, service, err)
	}
	return nil
}

// LinksForRepo returns the services built from repo (case ignored, as GitHub does).
func (d *DB) LinksForRepo(ctx context.Context, repo string) ([]RepoLink, error) {
	rows, err := d.pool.Query(ctx, `select p.name, s.name, s.repo, s.deploy_branch from services s
		join projects p on p.id = s.project_id where lower(s.repo) = lower($1) order by p.name, s.name`, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoLink
	for rows.Next() {
		var l RepoLink
		if err := rows.Scan(&l.Project, &l.Service, &l.Repo, &l.Branch); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// FirstDelivery records a webhook delivery id and reports whether it is new.
// Ids older than a week are forgotten (GitHub redelivers within days).
func (d *DB) FirstDelivery(ctx context.Context, id string) (bool, error) {
	if _, err := d.pool.Exec(ctx, `delete from github_deliveries where received_at < now() - interval '7 days'`); err != nil {
		return false, err
	}
	tag, err := d.pool.Exec(ctx, `insert into github_deliveries (id) values ($1) on conflict (id) do nothing`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// RepoFor returns the repository and deploy branch a service is linked to
// ("" when it is not linked).
func (d *DB) RepoFor(ctx context.Context, project, service string) (string, string, error) {
	var repo, branch *string
	err := d.pool.QueryRow(ctx, `select s.repo, s.deploy_branch from services s join projects p on p.id = s.project_id
		where p.name = $1 and s.name = $2`, project, service).Scan(&repo, &branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("service %s/%s: %w", project, service, ErrNotFound)
	}
	if err != nil || repo == nil {
		return "", "", err
	}
	return *repo, *branch, nil
}
