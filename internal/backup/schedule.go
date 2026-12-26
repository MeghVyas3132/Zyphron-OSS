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
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cron"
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
	Docker     runtime.Execer
	Put        func([]release.Event) error
	Now        func() time.Time
	Log        *slog.Logger

	backup, test func(context.Context, Config) error // tests replace them

	st *schedulerState // read from disk once: with a full disk, what ran is still known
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
	}
	st := s.st
	c, err := LoadConfig(s.ConfigPath)
	if errors.Is(err, fs.ErrNotExist) {
		return // backups are not set up
	}
	// A config an edit broke means no backups: as bad as a failing one.
	s.record(st, &st.Config, KindFailed, "the backup settings cannot be used", err)
	if err != nil {
		return
	}
	if due(st.Backup, c.Schedule, c.location(), s.Now()) {
		s.run(ctx, st, &st.Backup, KindFailed, "the backup failed", func(ctx context.Context) error { return s.backup(ctx, c) })
	}
	// Nothing to test before the first backup, or while backups fail.
	if ctx.Err() == nil && !st.Backup.OK.IsZero() && !st.Backup.Failing && due(st.Test, c.TestSchedule, c.location(), s.Now()) {
		s.run(ctx, st, &st.Test, KindTestFailed, "the latest backup does not restore", func(ctx context.Context) error { return s.test(ctx, c) })
	}
}

func (s *Scheduler) defaults() {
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
	if s.test == nil {
		s.test = func(ctx context.Context, c Config) error {
			return RestoreTest(ctx, s.Docker, c.Target, c.Sources.Databases)
		}
	}
}

func (s *Scheduler) run(ctx context.Context, st *schedulerState, j *jobState, kind, what string, fn func(context.Context) error) {
	rctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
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
			if j == &st.Backup || j == &st.Test {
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
	if j.Ran.IsZero() || now.Sub(j.Ran) > 32*24*time.Hour {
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
		if sched.Match(m.In(loc)) {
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
