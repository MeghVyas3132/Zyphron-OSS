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

// LastPushes are the linked services that a push deployed before, with the commit
// of the newest push to the branch they deploy.
func (d *DB) LastPushes(ctx context.Context) (links []RepoLink, shas []string, err error) {
	rows, err := d.pool.Query(ctx, `select p.name, s.name, s.repo, s.deploy_branch, r.ref from services s
		join projects p on p.id = s.project_id
		join lateral (select ref from runs where project = p.name and service = s.name and branch = s.deploy_branch and trigger = 'push'
			and pr = 0 and lower(repo) = lower(s.repo) order by created_at desc, id desc limit 1) r on true
		where s.preview_pr is null order by p.name, s.name`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var l RepoLink
		var sha string
		if err := rows.Scan(&l.Project, &l.Service, &l.Repo, &l.Branch, &sha); err != nil {
			return nil, nil, err
		}
		links, shas = append(links, l), append(shas, sha)
	}
	return links, shas, rows.Err()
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

// ForgetDelivery drops a delivery id (its handling failed; a redelivery is new).
func (d *DB) ForgetDelivery(ctx context.Context, id string) error {
	_, err := d.pool.Exec(ctx, `delete from github_deliveries where id = $1`, id)
	return err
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

// PutDeployment records the GitHub Deployment of a release (the first one
// recorded stays).
func (d *DB) PutDeployment(ctx context.Context, release, repo string, installation, id int64) error {
	_, err := d.pool.Exec(ctx, `insert into github_deployments (release, repo, installation, deployment_id)
		values ($1, $2, $3, $4) on conflict (release) do nothing`, release, repo, installation, id)
	return err
}

// Deployment returns the GitHub Deployment of a release.
func (d *DB) Deployment(ctx context.Context, release string) (string, int64, int64, error) {
	var repo string
	var inst, id int64
	err := d.pool.QueryRow(ctx, `select repo, installation, deployment_id from github_deployments where release = $1`,
		release).Scan(&repo, &inst, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, 0, fmt.Errorf("github deployment of %s: %w", release, ErrNotFound)
	}
	return repo, inst, id, err
}
