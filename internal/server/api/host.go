package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

// TokenStore keeps the API tokens (db.DB).
type TokenStore interface {
	Tokens(ctx context.Context) ([]db.Token, error)
	CreateNamedToken(ctx context.Context, kind, name string) (string, error)
	RevokeOwnerToken(ctx context.Context, id int64) (bool, error)
}

func (s *server) mountTokens(mux *http.ServeMux, st TokenStore) {
	mux.Handle("GET /v1/tokens", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		list, err := st.Tokens(r.Context())
		if err != nil {
			s.fail(w, "list tokens", err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	}))
	mux.Handle("POST /v1/tokens", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad request: "+err.Error())
			return
		}
		if req.Name = strings.TrimSpace(req.Name); req.Name == "" || len(req.Name) > 60 {
			writeError(w, http.StatusUnprocessableEntity, "name what the token is for, in at most 60 characters")
			return
		}
		tok, err := st.CreateNamedToken(r.Context(), db.KindOwner, req.Name)
		if err != nil {
			s.fail(w, "create token", err)
			return
		}
		s.audit(r, "token.create", map[string]any{"name": req.Name})
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusCreated, map[string]string{"name": req.Name, "token": tok})
	}))
	mux.Handle("DELETE /v1/tokens/{id}", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		ok := false
		if err == nil {
			if ok, err = st.RevokeOwnerToken(r.Context(), id); err != nil {
				s.fail(w, "revoke token", err)
				return
			}
		}
		if !ok {
			writeError(w, http.StatusNotFound, "no owner token with this id")
			return
		}
		s.audit(r, "token.revoke", map[string]any{"token": id})
		w.WriteHeader(http.StatusNoContent)
	}))
}

// reboot tells about a restart of the server, plans one or cancels it.
func (s *server) reboot(w http.ResponseWriter, r *http.Request) {
	var q plan.RebootAsk
	switch r.Method {
	case http.MethodDelete:
		q.Cancel = true
	case http.MethodPost:
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&q); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "bad request: "+err.Error())
			return
		}
		if q.At.IsZero() {
			q.At = time.Now()
		}
		q.Cancel = false
	}
	a, err := s.asks.ask(r.Context(), plan.Ask{Reboot: &q})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	if r.Method != http.MethodGet {
		s.audit(r, map[bool]string{true: "host.reboot_cancel", false: "host.reboot"}[q.Cancel], map[string]any{"at": q.At})
	}
	out := struct {
		*plan.RebootStatus
		Quiet *time.Time `json:"quiet,omitempty"` // when visitors would notice least
	}{RebootStatus: a.Reboot}
	var known []ops.Learned
	if m := s.learned.Load(); m != nil {
		for _, l := range *m {
			known = append(known, l)
		}
	}
	if at, ok := ops.QuietHour(known, time.Now()); ok {
		out.Quiet = &at
	}
	writeJSON(w, http.StatusOK, out)
}

// disk tells what images take, and has unused ones removed.
func (s *server) disk(w http.ResponseWriter, r *http.Request) {
	q := plan.DiskAsk{Clean: r.Method == http.MethodPost, All: r.URL.Query().Get("all") == "true"}
	var err error
	if q.Keep, err = s.imagesToKeep(r.Context()); err != nil {
		s.fail(w, "read the releases", err)
		return
	}
	a, err := s.asks.ask(r.Context(), plan.Ask{Disk: &q})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	if q.Clean {
		s.audit(r, "host.clean", map[string]any{"all": q.All})
	}
	writeJSON(w, http.StatusOK, a.Disk)
}

// imagesToKeep are those a rollback needs: the last releases of every service,
// and every image known only by its id, which cannot be pulled again.
func (s *server) imagesToKeep(ctx context.Context) ([]string, error) {
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range snap.Projects {
		for _, svc := range p.Services {
			rels, err := s.model.Releases(ctx, p.Name, svc.Name)
			if err != nil {
				return nil, err
			}
			for i, rel := range rels {
				if i < 5 || strings.HasPrefix(rel.Image, "sha256:") {
					out = append(out, rel.Image)
				}
			}
		}
	}
	return out, nil
}

// drill starts a drill of a service, stops the one that runs, or tells how the
// last one went.
func (s *server) drill(w http.ResponseWriter, r *http.Request) {
	q := plan.DrillAsk{Stop: r.Method == http.MethodDelete}
	if r.Method == http.MethodPost {
		q.Start = &plan.Drill{}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(q.Start); err != nil {
			writeError(w, http.StatusBadRequest, "bad request: "+err.Error())
			return
		}
		q.Start.Project, q.Start.Service = r.PathValue("p"), r.PathValue("s")
	}
	a, err := s.asks.ask(r.Context(), plan.Ask{Drill: &q})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	switch {
	case q.Start != nil:
		s.audit(r, "service.drill", map[string]any{"project": q.Start.Project, "service": q.Start.Service, "kind": q.Start.Kind})
	case q.Stop:
		s.audit(r, "service.drill_stop", nil)
	}
	writeJSON(w, http.StatusOK, a.Drill)
}
