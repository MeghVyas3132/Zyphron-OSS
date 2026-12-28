package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

func (s *server) mountEmail(mux *http.ServeMux, st *mailconf.Store) {
	try := func(ctx context.Context, c mailconf.Settings) error {
		ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		now := time.Now()
		return c.Send(ctx, release.Event{ID: "email-test-" + now.Format(time.RFC3339Nano), Service: "zyphron", Kind: "email.test", At: now,
			Message: "Emails work. Zyphron writes here when something breaks, when it repaired something, and once a week with a report."})
	}
	get := func(w http.ResponseWriter, r *http.Request) {
		c, err := st.Get(r.Context())
		if err != nil {
			s.fail(w, "read the email settings", err)
			return
		}
		if c == nil {
			writeJSON(w, http.StatusOK, map[string]any{"set": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"set": true, "on_host": st.OnHost != nil, "from": c.From, "to": c.To, "via": c.Via()})
	}
	mux.Handle("GET /v1/email", s.auth("owner", get))
	// New settings are stored only after an email went out with them.
	mux.Handle("PUT /v1/email", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		if st.OnHost != nil {
			writeError(w, http.StatusConflict, "email is set in /etc/zyphron/zyphron.env on the server: remove it there first")
			return
		}
		var f mailconf.Form
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&f); err != nil {
			writeError(w, http.StatusBadRequest, "bad request: "+err.Error())
			return
		}
		c, err := f.Settings()
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		if err := try(r.Context(), c); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "the test email was not sent: "+err.Error())
			return
		}
		if err := st.Put(r.Context(), &c); err != nil {
			s.fail(w, "store the email settings", err)
			return
		}
		s.audit(r, "email.set", map[string]any{"via": c.Via(), "to": c.To})
		get(w, r)
	}))
	mux.Handle("POST /v1/email/test", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		c, err := st.Get(r.Context())
		if err != nil {
			s.fail(w, "read the email settings", err)
			return
		}
		if c == nil {
			writeError(w, http.StatusConflict, "email is not set up")
			return
		}
		if err := try(r.Context(), *c); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "the test email was not sent: "+err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.Handle("DELETE /v1/email", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		if st.OnHost != nil {
			writeError(w, http.StatusConflict, "email is set in /etc/zyphron/zyphron.env on the server: remove it there")
			return
		}
		if err := st.Put(r.Context(), nil); err != nil {
			s.fail(w, "forget the email settings", err)
			return
		}
		s.audit(r, "email.remove", nil)
		w.WriteHeader(http.StatusNoContent)
	}))
	// The agent emails what the server cannot say: that it, or its database, is down.
	mux.Handle("GET /v1/agent/email", s.auth("agent", func(w http.ResponseWriter, r *http.Request) {
		var out mailconf.Settings
		if st.OnHost == nil { // the agent reads the same file itself
			c, err := st.Get(r.Context())
			if err != nil {
				s.fail(w, "read the email settings", err)
				return
			}
			if c != nil {
				out = *c
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	}))
}
