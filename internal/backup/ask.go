package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// Results of a restore the owner asked for. They are news, not open problems.
const (
	KindRestored      = "restore.done"
	KindRestoreFailed = "restore.failed"
)

const (
	listEvery = 5 * time.Minute // how old the list of snapshots may be
	listWait  = 6 * time.Second // an answer waits for it; a slow repository's list comes with the next
)

// Busy says a backup, test or restore is running or about to.
func (s *Scheduler) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running != "" || s.asked != nil
}

// Ask starts what the owner asks for, in turn with the scheduled runs, and
// tells how the backups are.
func (s *Scheduler) Ask(ctx context.Context, q plan.BackupAsk) (plan.BackupStatus, error) {
	s.defaults()
	out := plan.BackupStatus{Databases: []string{}, Files: []string{}, Snapshots: []plan.BackupSnapshot{}, Uncovered: []string{}}
	c, managed, err := s.config()
	out.Managed = managed
	if q.Start == plan.BackupSetup {
		if err == nil || !errors.Is(err, fs.ErrNotExist) {
			return out, errors.New("backups are set up already")
		}
		if err := s.prepare(ctx, q.Setup); err != nil {
			return out, err
		}
		out.Queued = plan.BackupSetup
		return out, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		if q.Start != "" {
			return out, errors.New("backups are not set up yet")
		}
		out.Uncovered = names(s.found(ctx, Config{}))
		s.mu.Lock()
		defer s.mu.Unlock()
		if out.Running = s.running; s.asked != nil {
			out.Queued = s.asked.Start
		}
		if s.setupErr != nil {
			out.Problem = "the backups could not be set up: " + s.setupErr.Error()
		}
		return out, nil
	}
	out.Set = true
	if err != nil {
		if q.Start != "" {
			return out, fmt.Errorf("the backup settings cannot be used: %w", err)
		}
		out.Problem = err.Error()
		return out, nil
	}
	if q.Start == plan.BackupPassword {
		b, err := os.ReadFile(c.Target.PasswordFile)
		if err != nil {
			return out, err
		}
		out.Password, out.Where = strings.TrimSpace(string(b)), safeRepo(c.Target.Repo)
		return out, nil
	}
	if q.Start == plan.BackupAdd || q.Start == plan.BackupDrop {
		if !managed {
			return out, fmt.Errorf("you wrote the backup settings yourself: change %s in %s", q.Database, s.ConfigPath)
		}
		if c, err = s.change(ctx, q); err != nil {
			return out, err
		}
	} else if q.Start != "" {
		if err := s.queue(ctx, c, q); err != nil {
			return out, err
		}
	}
	out.Uncovered = names(s.found(ctx, c))
	out.Where, out.Schedule, out.Test, out.Timezone = safeRepo(c.Target.Repo), c.Schedule, c.TestSchedule, c.location().String()
	out.Databases = append(out.Databases, "zyphron")
	for _, db := range c.Sources.Databases {
		out.Databases = append(out.Databases, db.Name)
	}
	out.Files = append(append(out.Files, c.Sources.Paths...), c.Sources.Volumes...)

	if q.Start == "" {
		s.refresh(ctx, c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out.Running = s.running
	if s.asked != nil {
		out.Queued = s.asked.Start
	}
	run := func(j jobState) plan.JobRun { return plan.JobRun{Ran: j.Ran, OK: j.OK, Failing: j.Failing} }
	out.Backup, out.Tested, out.At = run(s.view.Backup), run(s.view.Test), s.listed
	if s.view.Others {
		out.Problem = errOthers.Error()
	}
	if s.listErr != nil {
		out.Problem = "the backups could not be listed: " + s.listErr.Error()
	}
	for _, sn := range slices.Backward(s.snapshots) {
		at, err := time.Parse(time.RFC3339Nano, sn.Time)
		if err != nil {
			continue
		}
		row := plan.BackupSnapshot{ID: sn.Short, At: at.UTC()}
		for _, tag := range sn.Tags {
			if tag == TagDatabase {
				row.Database = "zyphron"
			} else if name, ok := strings.CutPrefix(tag, TagDatabase+"-"); ok {
				row.Database = name
			}
		}
		if row.Database != "" || slices.Contains(sn.Tags, TagFiles) {
			out.Snapshots = append(out.Snapshots, row)
		}
	}
	return out, nil
}

var jobNames = map[string]string{plan.BackupRun: "backup", plan.BackupTest: "restore test", plan.BackupRestore: "restore", plan.BackupSetup: "first setup"}

var snapshotID = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// queue leaves q for the loop.
func (s *Scheduler) queue(ctx context.Context, c Config, q plan.BackupAsk) error {
	switch q.Start {
	case plan.BackupRun, plan.BackupTest:
	case plan.BackupRestore:
		if _, err := (Restore{Name: q.Database}).source(ctx, s.Docker, c.Sources); err != nil {
			return err
		}
		if q.Snapshot != "" && !snapshotID.MatchString(q.Snapshot) {
			return fmt.Errorf("%q is not a snapshot", q.Snapshot)
		}
	default:
		return fmt.Errorf("cannot start %q", q.Start)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case q.Start == plan.BackupTest && s.view.Backup.OK.IsZero():
		return errors.New("there is no backup to test yet")
	case s.running != "":
		return fmt.Errorf("a %s is running; ask again when it is done", jobNames[s.running])
	case s.asked != nil:
		return fmt.Errorf("a %s is about to start; ask again when it is done", jobNames[s.asked.Start])
	}
	s.asked = &q
	select {
	case s.wakeup() <- struct{}{}:
	default:
	}
	return nil
}

// wakeup is the channel that starts the loop early; s.mu is held.
func (s *Scheduler) wakeup() chan struct{} {
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	return s.wake
}

func (s *Scheduler) woken() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wakeup()
}

// takeAsked is what the owner asked for since the last tick. From here on it
// counts as running.
func (s *Scheduler) takeAsked() plan.BackupAsk {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asked == nil {
		return plan.BackupAsk{}
	}
	q := *s.asked
	s.asked, s.running = nil, q.Start
	return q
}

// runs notes what is running until the function it returns is called. The list
// of snapshots is then out of date.
func (s *Scheduler) runs(what string) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = what
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.running, s.listed = "", time.Time{}
	}
}

// idle says nothing runs any more: what was asked for may not have started.
func (s *Scheduler) idle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = ""
}

func (s *Scheduler) show(st schedulerState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.view = st
}

// restore loads a snapshot next to the live database and says where.
func (s *Scheduler) restore(ctx context.Context, c Config, q plan.BackupAsk) {
	rctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	defer s.runs(plan.BackupRestore)()
	into, err := s.restoreDB(rctx, c, Restore{Name: q.Database, Snapshot: q.Snapshot})
	kind, msg := KindRestored, fmt.Sprintf("%s was restored into the new database %s, next to the live one, which was not changed. Check it, then switch over (docs/INSTALL.md, Restoring)", q.Database, into)
	if err != nil {
		s.Log.Error("restore", "database", q.Database, "err", err)
		kind, msg = KindRestoreFailed, fmt.Sprintf("%s could not be restored; the live database was not changed: %v", q.Database, err)
	}
	now := s.Now().UTC()
	if err := s.Put([]release.Event{{ID: fmt.Sprintf("%s-%d", kind, now.UnixNano()), Service: eventService, Kind: kind, Message: msg, At: now}}); err != nil {
		s.Log.Error("queue restore event", "err", err)
	}
}

// refresh lists the snapshots again when the list is old. It waits a moment for
// it; the listing goes on when that is not enough.
func (s *Scheduler) refresh(ctx context.Context, c Config) {
	s.mu.Lock()
	if s.running != "" || s.Now().Sub(s.listed) < listEvery {
		s.mu.Unlock()
		return
	}
	done := s.listing
	if done == nil {
		done = make(chan struct{})
		s.listing = done
		go func() {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			list, err := s.list(lctx, c)
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.listErr = err; err == nil {
				s.snapshots = list
			}
			s.listed, s.listing = s.Now(), nil
			close(done)
		}()
	}
	s.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(listWait):
	}
}

var repoUser = regexp.MustCompile(`//[^/@]*@`)

// safeRepo is a restic repository without the user and password in its URL.
func safeRepo(repo string) string { return repoUser.ReplaceAllString(repo, "//") }
