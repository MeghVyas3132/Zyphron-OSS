package pipeline

import (
	"context"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// DBStore keeps runs in the server's database.
type DBStore struct{ DB *db.DB }

// CreateRun implements Store.
func (s DBStore) CreateRun(ctx context.Context, r Run) (string, error) {
	return s.DB.CreateRun(ctx, db.Run{Project: r.Project, Service: r.Service, Trigger: r.Trigger, Ref: r.Ref,
		Branch: r.Branch, PR: r.PR, Repo: r.Repo, Before: r.Before}, Steps)
}

// Superseded implements Store.
func (s DBStore) Superseded(ctx context.Context, project, service, branch, ref string) (bool, error) {
	return s.DB.Superseded(ctx, project, service, branch, ref)
}

// SetRun implements Store.
func (s DBStore) SetRun(ctx context.Context, id, status string) error {
	return s.DB.SetRunStatus(ctx, id, status)
}

// SetSHA implements Store.
func (s DBStore) SetSHA(ctx context.Context, id, sha string) error {
	return s.DB.SetRunSHA(ctx, id, sha)
}

// SetStep implements Store.
func (s DBStore) SetStep(ctx context.Context, id, step, status string) error {
	return s.DB.SetStepStatus(ctx, id, step, status)
}

// AppendLog implements Store.
func (s DBStore) AppendLog(ctx context.Context, id, step string, b []byte) error {
	return s.DB.AppendRunLog(ctx, id, step, b)
}

// RequireTests implements Store.
func (s DBStore) RequireTests(ctx context.Context, project, service string) (bool, error) {
	return s.DB.RequireTests(ctx, project, service)
}

var _ Store = DBStore{}
