package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// JobStore is what the job API needs from the database.
type JobStore interface {
	WaitForJob(ctx context.Context) (plan.Job, bool, error)
	AppendJobLog(ctx context.Context, id string, chunk []byte) (cancelled bool, err error)
	FinishJob(ctx context.Context, id string, exitCode int, errMsg string) error
	CancelJob(ctx context.Context, id string) error
}

// claimJob long-polls for a queued job and hands it to the calling agent.
func (s *server) claimJob(w http.ResponseWriter, r *http.Request) {
	wait := 30
	if v := r.URL.Query().Get("wait"); v != "" {
		var err error
		if wait, err = strconv.Atoi(v); err != nil || wait < 0 || wait > 60 {
			writeError(w, http.StatusBadRequest, "wait must be 0..60 seconds")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(wait)*time.Second)
	defer cancel()
	j, ok, err := s.jobs.WaitForJob(ctx)
	if err != nil {
		s.log.Error("claim job", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

// jobLogs appends output (the raw body; empty is a heartbeat) and answers
// whether the job was cancelled.
func (s *server) jobLogs(w http.ResponseWriter, r *http.Request) {
	chunk, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "log chunk larger than 1 MiB")
		return
	}
	cancelled, err := s.jobs.AppendJobLog(r.Context(), r.PathValue("id"), chunk)
	if s.jobError(w, "append job log", err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": cancelled})
}

func (s *server) jobResult(w http.ResponseWriter, r *http.Request) {
	var res plan.JobResult
	if !decode(w, r, &res) {
		return
	}
	if s.jobError(w, "finish job", s.jobs.FinishJob(r.Context(), r.PathValue("id"), res.ExitCode, res.Error)) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) cancelJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.jobError(w, "cancel job", s.jobs.CancelJob(r.Context(), id)) {
		return
	}
	if err := s.store.Audit(r.Context(), "owner", "job.cancel", map[string]string{"job": id}); err != nil {
		s.log.Error("audit", "err", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// jobError writes the reply for err and reports whether there was one.
func (s *server) jobError(w http.ResponseWriter, what string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, plan.ErrNoJob):
		writeError(w, http.StatusNotFound, "no such running job")
	default:
		s.log.Error(what, "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
	return true
}
