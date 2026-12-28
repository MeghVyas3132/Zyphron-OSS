package web

import (
	"io/fs"
	"net/http/httptest"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func parsed(t *testing.T) *handler {
	t.Helper()
	h := &handler{assets: map[string]string{}, zipped: map[string][]byte{}}
	if err := h.loadAssets(); err != nil {
		t.Fatal(err)
	}
	if err := h.parse(); err != nil {
		t.Fatal(err)
	}
	return h
}

// A page that is not registered panics when it is opened.
func TestEveryPageIsRegistered(t *testing.T) {
	h := parsed(t)
	files, err := fs.Glob(templateFiles, "templates/*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		switch name := strings.TrimSuffix(path.Base(f), ".html"); name {
		case "app", "public", "parts":
		default:
			if h.pages[name] == nil {
				t.Errorf("%s is not in handler.parse", f)
			}
		}
	}
}

func TestBackupsPage(t *testing.T) {
	h := parsed(t)
	snaps := []plan.BackupSnapshot{{ID: "bbbbbbbb", At: time.Now(), Database: "shop"}, {ID: "cccccccc", At: time.Now()}}
	for name, c := range map[string]struct {
		d         backupsData
		want, not string
	}{
		"not set up":   {backupsData{}, "Not set up", "Back up now"},
		"agent silent": {backupsData{Silent: "it is away"}, "it is away", "Not set up"},
		"fine":         {backupsData{BackupStatus: plan.BackupStatus{Set: true, Schedule: "@daily", Test: "off", Snapshots: snaps}, State: "Backed up", Mode: "go", Shown: snaps}, "Restore a copy", " disabled"},
		"running":      {backupsData{BackupStatus: plan.BackupStatus{Set: true, Running: plan.BackupTest}, State: "Backed up", Mode: "go", Shown: snaps}, "A restore is being tested", "Not set up"},
		"broken":       {backupsData{BackupStatus: plan.BackupStatus{Set: true, Problem: "<no space>"}, Mode: "stop"}, "&lt;no space&gt;", "Not set up"},
	} {
		w := httptest.NewRecorder()
		h.show(w, "backups", "Backups", "backups", c.d)
		if b := w.Body.String(); w.Code != 200 || !strings.Contains(b, c.want) || strings.Contains(b, c.not) {
			t.Errorf("%s: status %d, want %q and not %q", name, w.Code, c.want, c.not)
		}
	}
}

func TestScheduleInWords(t *testing.T) {
	for in, want := range map[string]string{"0 3 * * *": "every day at 03:00", "30 4 * * 0": "every Sunday at 04:30", "off": "only when you ask",
		"*/5 * * * *": "on the schedule */5 * * * *", "0 3 1 * *": "on the schedule 0 3 1 * *"} {
		if got := when(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}
