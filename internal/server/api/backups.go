package api

import (
	"cmp"
	"net/http"
	"slices"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// backups is how the backups are and which there are (asked of the agent).
func (s *server) backups(w http.ResponseWriter, r *http.Request) {
	a, err := s.asks.ask(r.Context(), plan.Ask{Backup: &plan.BackupAsk{}})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	if a.Backup == nil { // an agent from before it could tell
		writeError(w, http.StatusUnprocessableEntity, "this agent is too old to tell; update it to the server's version")
		return
	}
	writeJSON(w, http.StatusOK, a.Backup)
}

// startBackup has the agent back up now, test a restore, or restore a database
// next to the live one. It also sets backups up, adds to them, leaves something out and
// tells their password; secrets are passed on, never stored or logged here.
func (s *server) startBackup(w http.ResponseWriter, r *http.Request) {
	var q plan.BackupAsk
	if !decode(w, r, &q) {
		return
	}
	q.Start = cmp.Or(q.Start, plan.BackupRun)
	if !slices.Contains([]string{plan.BackupRun, plan.BackupTest, plan.BackupRestore, plan.BackupSetup, plan.BackupAdd, plan.BackupDrop, plan.BackupPassword}, q.Start) {
		writeError(w, http.StatusBadRequest, "start must be run, test, restore, setup, add, drop or password")
		return
	}
	a, err := s.asks.ask(r.Context(), plan.Ask{Backup: &q})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	s.audit(r, "backup."+q.Start, map[string]any{"database": q.Database, "snapshot": q.Snapshot})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusAccepted, a.Backup)
}
