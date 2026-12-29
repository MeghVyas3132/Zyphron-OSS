package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cron"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Event kinds (each has a ".resolved" counterpart). Passing backups are only logged.
const (
	KindFailed     = "backup.failed"
	KindTestFailed = "backup.test_failed"
	// eventService is what backup events are filed under.
	eventService = "zyphron-backup"
)

const (
	retryAfter  = time.Hour      // a failed backup or restore test runs again after this
	remindAfter = 24 * time.Hour // and is reported again after this while it keeps failing
	runTimeout  = 6 * time.Hour
)

// Scheduler backs up, applies the retention and tests restores on the
// schedule of the config, which it reads again every time. It runs in the
// agent, so backups go on while Zyphron's server is down.
type Scheduler struct {
	ConfigPath string
	StatePath  string // survives restarts: a missed backup runs late, none twice
	// ManagedPath is the config the dashboard writes, used while ConfigPath does
	// not exist ("": there is none).
	ManagedPath string
	Docker      runtime.Execer
	Put         func([]release.Event) error
	Now         func() time.Time
	Log         *slog.Logger

	backup, test func(context.Context, Config) error // tests replace them
	restoreDB    func(context.Context, Config, Restore) (string, error)
	list         func(context.Context, Config) ([]Snapshot, error)
	create       func(context.Context, Config) error

	swept bool // leftovers of an earlier agent are gone

	st *schedulerState // read from disk once: with a full disk, what ran is still known

	changing sync.Mutex // held while the dashboard's settings are changed

	// What the owner asks for from outside the loop.
	mu        sync.Mutex
	asked     *plan.BackupAsk // waits for the loop
	wake      chan struct{}
	running   string
	view      schedulerState // a copy of st
	snapshots []Snapshot
	listed    time.Time
	listing   chan struct{} // closed when the listing under way is done
	listErr   error
	setupErr  error
}

// jobState is the last run of the backup or of the restore test.
type jobState struct {
	Ran      time.Time `json:"ran"`
	OK       time.Time `json:"ok"` // the last that passed
	Failing  bool      `json:"failing,omitempty"`
	Reported time.Time `json:"reported"`
}

type schedulerState struct {
	Config jobState `json:"config"`
	Backup jobState `json:"backup"`
	Test   jobState `json:"test"`
	// Unsure: whose backups the storage holds has not been found out yet, or
	// (Others) they are another server's and nobody said to go on.
	Unsure bool `json:"unsure,omitempty"`
	Others bool `json:"others,omitempty"`
}

// Loop ticks every minute until ctx ends. A backup runs inside it, so there
// is never more than one.
func (s *Scheduler) Loop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		s.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.woken():
		}
	}
}

// Tick runs what is due.
func (s *Scheduler) Tick(ctx context.Context) {
	s.defaults()
	if s.st == nil {
		st, err := s.load()
		if err != nil {
			s.Log.Error("backup state unreadable; starting over", "err", err)
		}
		s.st = &st
		s.show(st)
	}
	if !s.swept { // at boot Docker may not answer yet
		err := removeLeftovers(ctx, s.Docker)
		if s.swept = err == nil; err != nil {
			s.Log.Warn("remove what is left of a restore test", "err", err)
		}
	}
	st := s.st
	ask := s.takeAsked()
	defer s.idle()
	if ask.Start == plan.BackupSetup {
		if s.setUp(ctx) == nil {
			*st = schedulerState{} // what ran before went to another place
			s.show(*st)
		}
	}
	c, _, err := s.config()
	if errors.Is(err, fs.ErrNotExist) {
		return // backups are not set up
	}
	// A config an edit broke means no backups: as bad as a failing one.
	s.record(st, &st.Config, KindFailed, "the backup settings cannot be used", err)
	if err != nil {
		return
	}
	if ask.Start == plan.BackupRestore {
		s.restore(ctx, c, ask)
	}
	if ask.Start == plan.BackupRun || due(st.Backup, c.Schedule, c.location(), s.Now()) {
		s.run(ctx, st, &st.Backup, KindFailed, "the backup failed", func(ctx context.Context) error {
			if err := s.mayBackUp(ctx, st, c, ask.Start == plan.BackupRun); err != nil {
				return err
			}
			return s.backup(ctx, c)
		})
	}
	// Nothing to test before the first backup, or while backups fail.
	if ctx.Err() == nil && !st.Backup.OK.IsZero() && (ask.Start == plan.BackupTest || !st.Backup.Failing && due(st.Test, c.TestSchedule, c.location(), s.Now())) {
		s.run(ctx, st, &st.Test, KindTestFailed, "the latest backup does not restore", func(ctx context.Context) error { return s.test(ctx, c) })
	}
}

// mayBackUp looks into the storage before the first backup of all, unless the
// owner asked for it.
func (s *Scheduler) mayBackUp(ctx context.Context, st *schedulerState, c Config, asked bool) error {
	if asked || !st.Unsure && !st.Backup.Ran.IsZero() {
		st.Unsure, st.Others = false, false
		return nil
	}
	st.Unsure, st.Others = true, false
	snaps, err := s.list(ctx, c)
	if err != nil {
		return err
	}
	st.Others = onlyOthers(snaps)
	if st.Unsure = st.Others; st.Others {
		return errOthers
	}
	return nil
}

func (s *Scheduler) defaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	if s.backup == nil {
		s.backup = func(ctx context.Context, c Config) error {
			_, err := RunAll(ctx, s.Docker, c)
			return err
		}
	}
	if s.restoreDB == nil {
		s.restoreDB = func(ctx context.Context, c Config, r Restore) (string, error) {
			return RestoreDatabase(ctx, s.Docker, c.Target, c.Sources, r)
		}
	}
	if s.create == nil {
		s.create = func(ctx context.Context, c Config) error { return Init(ctx, s.Docker, c.Target) }
	}
	if s.list == nil {
		s.list = func(ctx context.Context, c Config) ([]Snapshot, error) { return Snapshots(ctx, s.Docker, c.Target) }
	}
	if s.test == nil {
		s.test = func(ctx context.Context, c Config) error {
			return RestoreTest(ctx, s.Docker, c.Target, c.Sources.Databases)
		}
	}
}

func (s *Scheduler) run(ctx context.Context, st *schedulerState, j *jobState, kind, what string, fn func(context.Context) error) {
	rctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	defer s.runs(map[string]string{KindFailed: plan.BackupRun, KindTestFailed: plan.BackupTest}[kind])()
	err := fn(rctx)
	if ctx.Err() != nil {
		return // the agent is stopping: run again when it is back
	}
	s.record(st, j, kind, what, err)
}

// record notes a run's result in the state and reports a change.
func (s *Scheduler) record(st *schedulerState, j *jobState, kind, what string, err error) {
	now := s.Now().UTC()
	was := *j
	if err != nil {
		s.Log.Error(what, "err", err)
		j.Ran, j.Failing = now, true
		if !was.Failing || now.Sub(was.Reported) >= remindAfter {
			msg := what + ": " + err.Error()
			if errors.Is(err, errOthers) {
				msg = err.Error()
			} else if j == &st.Backup || j == &st.Test {
				last := "it has never passed"
				if !j.OK.IsZero() {
					last = "it last passed " + j.OK.Format("2006-01-02 15:04") + " UTC"
				}
				msg += "\n(" + last + "; it runs again in an hour)"
			}
			if s.event(kind, msg, now) {
				j.Reported = now
			}
		}
	} else {
		if j != &st.Config {
			s.Log.Info("passed", "job", kind)
			j.Ran, j.OK = now, now
		}
		if was.Failing {
			// Reported again next time if it could not be queued.
			j.Failing = !s.event(kind+".resolved", "passes again", now)
		}
	}
	s.show(*st)
	if *j != was {
		if err := s.save(*st); err != nil {
			s.Log.Error("backup state", "err", err)
		}
	}
}

func (s *Scheduler) event(kind, msg string, now time.Time) bool {
	err := s.Put([]release.Event{{ID: fmt.Sprintf("%s-%d", kind, now.UnixNano()), Service: eventService, Kind: kind, Message: msg, At: now}})
	if err != nil {
		s.Log.Error("queue backup event", "err", err)
	}
	return err == nil
}

// due reports whether spec had a run between the last one and now.
func due(j jobState, spec string, loc *time.Location, now time.Time) bool {
	if spec == ScheduleOff {
		return false
	}
	// In the future: it ran while the clock was wrong.
	if j.Ran.IsZero() || now.Sub(j.Ran) > 32*24*time.Hour || j.Ran.Sub(now) > 10*time.Minute {
		return true
	}
	if j.Failing {
		return now.Sub(j.Ran) >= retryAfter
	}
	sched, err := cron.Parse(spec)
	if err != nil {
		return false // LoadConfig checked it
	}
	for m := j.Ran.Truncate(time.Minute).Add(time.Minute); !m.After(now); m = m.Add(time.Minute) {
		if sched.Due(m, loc) {
			return true
		}
	}
	return false
}

func (s *Scheduler) load() (schedulerState, error) {
	var st schedulerState
	b, err := os.ReadFile(s.StatePath)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(b, &st)
	return st, err
}

func (s *Scheduler) save(st schedulerState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.StatePath), 0o700); err != nil {
		return err
	}
	tmp := s.StatePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.StatePath)
}
