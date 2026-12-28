package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// Runner starts and cancels pipeline runs (pipeline.Runner satisfies it).
type Runner interface {
	Start(ctx context.Context, req pipeline.Request) (string, error)
	Cancel(id string) bool
	// CancelPR stops the runs of a pull request (it was closed) and returns how many.
	CancelPR(project, service string, pr int) int
}

// RunStore reads runs (db.DB satisfies it).
type RunStore interface {
	Runs(ctx context.Context, project string, limit int) ([]db.Run, error)
	GetRun(ctx context.Context, id string) (db.Run, error)
	RunLogs(ctx context.Context, id string, after int64) ([]db.RunLogChunk, error)
	ActiveRunCount(ctx context.Context) (int, error)
	RequireTests(ctx context.Context, project, service string) (bool, error)
}

func (s *server) startRun(w http.ResponseWriter, r *http.Request) {
	project, service := r.PathValue("p"), r.PathValue("s")
	var body struct {
		Ref  string `json:"ref"`
		Repo string `json:"repo"`
	}
	if !decode(w, r, &body) {
		return
	}
	if _, err := s.runStore.RequireTests(r.Context(), project, service); err != nil {
		s.fail(w, "start run", err)
		return
	}
	var branch string
	if body.Repo == "" && s.github != nil {
		// A linked service builds its repository, by default its deploy branch.
		repo, deploy, err := s.github.Links.RepoFor(r.Context(), project, service)
		if err != nil {
			s.fail(w, "start run", err)
			return
		}
		if body.Repo = repo; repo != "" && body.Ref == "" {
			body.Ref, branch = deploy, deploy
		}
	}
	if body.Ref == "" {
		writeError(w, http.StatusBadRequest, "ref is required")
		return
	}
	id, err := s.runs.Start(r.Context(), pipeline.Request{Project: project, Service: service, Trigger: "manual",
		Ref: body.Ref, Branch: branch, Repo: body.Repo})
	if err != nil {
		s.fail(w, "start run", err)
		return
	}
	s.audit(r, "run.start", map[string]string{"run": id, "project": project, "service": service, "ref": body.Ref})
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

func (s *server) listRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.runStore.Runs(r.Context(), r.URL.Query().Get("project"), 50)
	if err != nil {
		s.fail(w, "list runs", err)
		return
	}
	if runs == nil {
		runs = []db.Run{}
	}
	writeJSON(w, http.StatusOK, runs)
}

func (s *server) getRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.runStore.GetRun(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, "get run", err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

// runLogs returns output after sequence number ?after=; the CLI follows a
// run by asking again with the last seq it saw.
func (s *server) runLogs(w http.ResponseWriter, r *http.Request) {
	after := int64(0)
	if v := r.URL.Query().Get("after"); v != "" {
		var err error
		if after, err = strconv.ParseInt(v, 10, 64); err != nil || after < 0 {
			writeError(w, http.StatusBadRequest, "after must be a non-negative sequence number")
			return
		}
	}
	chunks, err := s.runStore.RunLogs(r.Context(), r.PathValue("id"), after)
	if err != nil {
		s.fail(w, "run logs", err)
		return
	}
	if chunks == nil {
		chunks = []db.RunLogChunk{}
	}
	writeJSON(w, http.StatusOK, chunks)
}

func (s *server) cancelRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.runs.Cancel(id) {
		writeError(w, http.StatusConflict, "run "+id+" is not running")
		return
	}
	s.audit(r, "run.cancel", map[string]string{"run": id})
	w.WriteHeader(http.StatusNoContent)
}
