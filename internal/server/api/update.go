package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// busy tells the updater what a restart of this server would cut off.
func (s *server) busy(w http.ResponseWriter, r *http.Request) {
	out := struct {
		Busy string `json:"busy"`
	}{}
	if s.runStore != nil {
		n, err := s.runStore.ActiveRunCount(r.Context())
		if err != nil {
			s.fail(w, "count the runs", err)
			return
		}
		switch {
		case n == 1:
			out.Busy = "a build is running"
		case n > 1:
			out.Busy = fmt.Sprintf("%d builds are running", n)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) askUpdate(w http.ResponseWriter, r *http.Request, q plan.UpdateAsk) bool {
	a, err := s.asks.ask(r.Context(), plan.Ask{Update: &q})
	if err != nil {
		s.askFailed(w, err)
		return false
	}
	writeJSON(w, http.StatusOK, a.Update)
	return true
}

func (s *server) updateStatus(w http.ResponseWriter, r *http.Request) {
	s.askUpdate(w, r, plan.UpdateAsk{Check: r.URL.Query().Get("check") == "true"})
}

func (s *server) setUpdates(w http.ResponseWriter, r *http.Request) {
	var p plan.UpdatePolicy
	d := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		writeError(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	if s.askUpdate(w, r, plan.UpdateAsk{Policy: &p}) {
		s.audit(r, "update.policy", p)
	}
}

func (s *server) startUpdate(w http.ResponseWriter, r *http.Request) {
	if s.askUpdate(w, r, plan.UpdateAsk{Install: true}) {
		s.audit(r, "update.install", nil)
	}
}

func (s *server) cancelUpdate(w http.ResponseWriter, r *http.Request) {
	if s.askUpdate(w, r, plan.UpdateAsk{Cancel: true}) {
		s.audit(r, "update.cancel", nil)
	}
}
