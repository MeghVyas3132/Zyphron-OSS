package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

const minimal = "target: {repo: /r, password_file: /x}\nsources: {postgres_container: pg, db_name: d, db_user: u, paths: []}\n"

type sched struct {
	*Scheduler
	now         time.Time
	runs, tests int
	runErr      error
	testErr     error
	there       []Snapshot // in the storage
	listErr     error
	evs         []release.Event
}

func newSched(t *testing.T, config string) *sched {
	t.Helper()
	s := &sched{now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
	s.Scheduler = s.open(writeConfig(t, config), filepath.Join(t.TempDir(), "backup.json"))
	return s
}

func (s *sched) open(config, state string) *Scheduler {
	return &Scheduler{ConfigPath: config, StatePath: state, Now: func() time.Time { return s.now },
		Put:    func(evs []release.Event) error { s.evs = append(s.evs, evs...); return nil },
		backup: func(context.Context, Config) error { s.runs++; return s.runErr },
		test:   func(context.Context, Config) error { s.tests++; return s.testErr },
		list:   func(context.Context, Config) ([]Snapshot, error) { return s.there, s.listErr }}
}

func (s *sched) at(d time.Duration) { s.now = s.now.Add(d); s.Tick(context.Background()) }

func (s *sched) kinds() string {
	var k []string
	for _, e := range s.evs {
		k = append(k, e.Kind)
	}
	return strings.Join(k, " ")
}

// A config with no schedule still backs up daily and tests weekly; the first
// backup runs at once.
func TestSchedulerDefaults(t *testing.T) {
	s := newSched(t, minimal)
	s.at(0)
	if s.runs != 1 || s.tests != 1 {
		t.Fatalf("first pass: %d backups, %d tests", s.runs, s.tests)
	}
	for range 7 * 24 * 4 { // a week, every 15 minutes
		s.at(15 * time.Minute)
	}
	if s.runs != 8 || s.tests != 2 {
		t.Fatalf("after a week: %d backups, %d tests, want 8 and 2", s.runs, s.tests)
	}
	if len(s.evs) != 0 {
		t.Fatalf("events for passing backups: %v", s.kinds())
	}
}

// A restart neither repeats a backup nor loses one missed while down.
func TestSchedulerSurvivesRestart(t *testing.T) {
	s := newSched(t, minimal+"schedule: \"0 3 * * *\"\n")
	s.at(0)
	s.Scheduler = s.open(s.ConfigPath, s.StatePath)
	s.at(time.Hour)
	if s.runs != 1 {
		t.Fatalf("a restart repeated the backup: %d", s.runs)
	}
	s.Scheduler = s.open(s.ConfigPath, s.StatePath)
	s.at(20 * time.Hour) // 09:00: down at 03:00
	if s.runs != 2 {
		t.Fatalf("the missed backup did not run: %d", s.runs)
	}
}

// A failure is reported at once, retried hourly, reported again daily while
// it lasts, and resolved.
func TestSchedulerReportsFailures(t *testing.T) {
	s := newSched(t, minimal)
	s.runErr = errors.New("restic backup: exit 1: no such bucket")
	s.at(0)
	if s.kinds() != KindFailed || !strings.Contains(s.evs[0].Message, "no such bucket") {
		t.Fatalf("events %+v", s.evs)
	}
	s.at(30 * time.Minute)
	if s.runs != 1 {
		t.Fatal("retried too soon")
	}
	s.at(31 * time.Minute)
	if s.runs != 2 || len(s.evs) != 1 {
		t.Fatalf("%d runs, events %s", s.runs, s.kinds())
	}
	for range 24 {
		s.at(time.Hour)
	}
	if s.kinds() != KindFailed+" "+KindFailed {
		t.Fatalf("a day later: %s", s.kinds())
	}
	s.runErr = nil
	s.at(time.Hour)
	if !strings.HasSuffix(s.kinds(), KindFailed+".resolved") {
		t.Fatalf("not resolved: %s", s.kinds())
	}
	s.evs, s.testErr = nil, errors.New("0 tables")
	s.at(8 * 24 * time.Hour)
	if s.kinds() != KindTestFailed {
		t.Fatalf("a failed restore test: %s", s.kinds())
	}
}

// A backup cut short by the agent stopping is no failure: it runs again.
func TestSchedulerStoppedMidBackup(t *testing.T) {
	s := newSched(t, minimal)
	ctx, cancel := context.WithCancel(context.Background())
	s.backup = func(context.Context, Config) error { s.runs++; cancel(); return context.Canceled }
	s.Tick(ctx)
	if len(s.evs) != 0 {
		t.Fatalf("events %s", s.kinds())
	}
	s.Scheduler = s.open(s.ConfigPath, s.StatePath)
	s.at(time.Minute)
	if s.runs != 2 {
		t.Fatalf("not run again: %d", s.runs)
	}
}

func TestSchedulerConfig(t *testing.T) {
	off := newSched(t, minimal+"schedule: \"off\"\ntest_schedule: \"off\"\n")
	off.at(0)
	off.at(48 * time.Hour)
	if off.runs+off.tests != 0 {
		t.Fatal("ran while off")
	}
	none := newSched(t, minimal)
	none.ConfigPath += ".missing"
	none.at(0)
	if none.runs != 0 || len(none.evs) != 0 {
		t.Fatalf("no config: %d runs, %s", none.runs, none.kinds())
	}
	// A config broken by an edit is a backup that does not happen.
	bad := newSched(t, minimal+"schedul: x\n")
	bad.at(0)
	if bad.runs != 0 || bad.kinds() != KindFailed {
		t.Fatalf("broken config: %d runs, %s", bad.runs, bad.kinds())
	}
	// Local time.
	tz := newSched(t, minimal+"schedule: \"0 3 * * *\"\ntimezone: Asia/Kolkata\n")
	tz.at(0)
	tz.at(9*time.Hour + 29*time.Minute)
	if tz.runs != 1 {
		t.Fatal("ran before 03:00 in Kolkata (21:30 UTC)")
	}
	tz.at(time.Minute)
	if tz.runs != 2 {
		t.Fatal("did not run at 03:00 in Kolkata")
	}
	for name, extra := range map[string]string{"schedule": "schedule: \"61 * * * *\"", "test schedule": "test_schedule: x",
		"timezone": "timezone: Mars/Base", "keep nothing": "keep: {daily: 0, weekly: 0, monthly: 0}", "negative": "keep: {daily: -1}"} {
		if _, err := LoadConfig(writeConfig(t, minimal+extra+"\n")); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c, err := LoadConfig(writeConfig(t, minimal))
	if err != nil || c.Keep != (Keep{Daily: 7, Weekly: 4, Monthly: 6}) {
		t.Fatalf("default retention %+v %v", c.Keep, err)
	}
}

// With a full disk the state cannot be saved: the backup must not then run,
// and email, every minute.
func TestSchedulerWithoutADiskForItsState(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "backup.yaml")
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("target: {repo: /r, password_file: "+pw+"}\nsources: {postgres_container: pg, db_name: z, db_user: z}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now, runs, events := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), 0, 0
	s := &Scheduler{ConfigPath: config, StatePath: filepath.Join(pw, "not-a-directory", "state.json"),
		Now:    func() time.Time { return now },
		Put:    func(evs []release.Event) error { events += len(evs); return nil },
		list:   func(context.Context, Config) ([]Snapshot, error) { return nil, nil },
		backup: func(context.Context, Config) error { runs++; return errors.New("disk full") },
		test:   func(context.Context, Config) error { return nil }}
	for range 5 {
		s.Tick(context.Background())
		now = now.Add(time.Minute)
	}
	if runs != 1 || events != 1 {
		t.Fatalf("%d runs and %d events in five minutes, want one each", runs, events)
	}
}

// A new server given the old one's storage must not back its empty databases up
// over the real ones before anybody restored them.
func TestNewServerLeavesTheOldOnesBackupsAlone(t *testing.T) {
	s := newSched(t, minimal)
	s.there, s.listErr = []Snapshot{{Host: "zyphron-0ld", Tags: []string{"zyphron-db-shop"}}}, errors.New("no route")
	s.at(0)
	if s.runs != 0 || s.kinds() != KindFailed || !strings.Contains(s.evs[0].Message, "no route") {
		t.Fatalf("%d backups into a storage nobody could look at, %+v", s.runs, s.evs)
	}
	s.listErr, s.evs = nil, nil
	s.at(25 * time.Hour)
	s.Scheduler = s.open(s.ConfigPath, s.StatePath) // a restart forgets nothing
	s.at(2 * time.Hour)
	if s.runs != 0 || s.kinds() != KindFailed || !strings.Contains(s.evs[0].Message, "another server") || strings.Contains(s.evs[0].Message, "again in an hour") {
		t.Fatalf("%d backups, %+v", s.runs, s.evs)
	}
	st, err := s.Ask(t.Context(), plan.BackupAsk{})
	if err != nil || !strings.Contains(st.Problem, "another server") {
		t.Fatalf("%+v %v", st, err)
	}
	// The owner says go on; when that one fails, the next follows by itself.
	s.runErr = errors.New("bucket full")
	if _, err := s.Ask(t.Context(), plan.BackupAsk{Start: plan.BackupRun}); err != nil {
		t.Fatal(err)
	}
	s.at(time.Second)
	s.runErr = nil
	s.at(2 * time.Hour)
	if st, _ := s.Ask(t.Context(), plan.BackupAsk{}); s.runs != 2 || st.Problem != "" || st.Backup.OK.IsZero() {
		t.Fatalf("%d backups after the owner said so, %+v", s.runs, st)
	}

	// Our own there too: `zyphron backup run` was the word.
	own := newSched(t, minimal)
	own.there = append(s.there, Snapshot{Host: backupHost, Tags: []string{TagFiles}})
	if own.at(0); own.runs != 1 {
		t.Fatal("held back by its own backups")
	}
	// An install that backed up before it knew about any of this.
	old := newSched(t, minimal)
	if err := os.WriteFile(old.StatePath, []byte(`{"backup":{"ran":"2026-12-25T03:00:00Z","ok":"2026-12-25T03:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old.there = s.there
	if old.at(0); old.runs != 1 {
		t.Fatal("an update stopped the backups")
	}
}

func TestHostName(t *testing.T) {
	id := func(s string) string {
		p := filepath.Join(t.TempDir(), "id")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return hostName(p)
	}
	if a, b := id("0123456789abcdef\n"), id("fedcba9876543210\n"); a == b || a != id("0123456789abcdef") || strings.Contains(a, "0123") {
		t.Fatal(a, b)
	}
	if got := hostName("/nonexistent"); got != "zyphron" || id("") != "zyphron" {
		t.Fatal(got)
	}
}
