package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

type backupsData struct {
	plan.BackupStatus
	When   string
	Drop   []string // what may be left out
	Silent string   // why the agent did not answer
	Mode   string
	State  string
	Shown  []plan.BackupSnapshot
	Older  int
}

func (h *handler) backups(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var d backupsData
	code, body := h.call(r.WithContext(ctx), http.MethodGet, "/v1/backups", nil)
	if code != http.StatusOK {
		d.Silent = apiError(body)
	} else if err := json.Unmarshal(body, &d.BackupStatus); err != nil {
		h.oops(w, "read the backups", err)
		return
	}
	switch {
	case d.Backup.Failing || d.Problem != "":
		d.Mode, d.State = "stop", "The last backup failed"
		if !d.Backup.Failing {
			d.State = "Something is wrong with the backups"
		}
	case d.Tested.Failing:
		d.Mode, d.State = "stop", "The latest backup does not restore"
	case d.Backup.OK.IsZero():
		d.Mode, d.State = "wait", "No backup has been made yet"
	case d.Tested.OK.IsZero():
		d.Mode, d.State = "wait", "Backed up, but no restore has been tested yet"
	default:
		d.Mode, d.State = "go", "Backed up, and a restore passed its test"
	}
	d.When = "Backed up " + when(d.Schedule) + ", a restore tested " + when(d.Test) + " (" + d.Timezone + ")"
	if d.Managed {
		for _, x := range slices.Concat(d.Databases, d.Files) {
			if x != "zyphron" && !strings.Contains(x, "/zyphron") && x != "zyphron-caddy-data" {
				d.Drop = append(d.Drop, x)
			}
		}
	}
	d.Shown = d.Snapshots[:min(len(d.Snapshots), 60)]
	d.Older = len(d.Snapshots) - len(d.Shown)
	h.show(w, "backups", "Backups", "machine", d)
}

// when says a schedule in words; an unusual one stays as it is.
func when(spec string) string {
	f := strings.Fields(spec)
	if spec == "off" {
		return "only when you ask"
	}
	if len(f) == 5 && f[2] == "*" && f[3] == "*" {
		m, err1 := strconv.Atoi(f[0])
		hr, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			at := fmt.Sprintf(" at %02d:%02d", hr, m)
			if f[4] == "*" {
				return "every day" + at
			}
			if d, err := strconv.Atoi(f[4]); err == nil && d >= 0 && d <= 7 {
				return "every " + time.Weekday(d%7).String() + at
			}
		}
	}
	return "on the schedule " + spec
}

// recovery is a file to keep somewhere else: with it the backups can be read
// when this server is gone. It is a POST, so no link can ask for it.
func (h *handler) recovery(w http.ResponseWriter, r *http.Request) {
	code, body := h.call(r, http.MethodPost, "/v1/backups", plan.BackupAsk{Start: plan.BackupPassword})
	var b plan.BackupStatus
	if code/100 != 2 {
		http.Error(w, "The recovery file could not be made: "+apiError(body), code)
		return
	}
	if err := json.Unmarshal(body, &b); err != nil {
		h.oops(w, "read the backups", err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="zyphron-recovery.txt"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprintf(w, recoveryFile, b.Where, b.Password)
}

const recoveryFile = `Zyphron recovery file. Keep it in a password manager, not on the server.
Whoever has it and can reach the backups can read everything in them.

Backups are at:  %s
Password:        %s

If the server is lost:
1. Install Zyphron on a new server.
2. On its Backups page, set up backups with the same place and keys, and put
   the password above under "There are backups there already". The new server
   leaves them alone, and makes none, until you press "Back up now".
3. The files of /etc/zyphron, with the master key, are in the backup:
   sudo zyphron backup restore-files /root/restored
4. Start the databases of your apps, empty, under their old names. Then restore
   from the list.
5. When everything is back, press "Back up now".
`
