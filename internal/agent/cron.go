package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cron"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Cron event kinds. A failure is reported when a job starts failing (with its
// last output) and resolved when it passes again, not on every failed run.
const (
	KindCronFailed  = "cron.failed"
	KindCronSkipped = "cron.skipped"
	// LabelCron marks a cron job's container: <service id>/<job name>.
	LabelCron = runtime.LabelCron
)

const defaultCronTimeout = time.Hour

// cronRunner runs services' cron jobs in their stable version. It lives on
// the agent, so jobs keep running while the server is down, like host cron.
type cronRunner struct {
	jobs release.JobRunner
	put  func([]release.Event) error

	last    time.Time // the last minute handled
	mu      sync.Mutex
	running map[string]bool
	skipped map[string]time.Time // when a skipped run was last reported
	failing map[string]bool
	path    string // keeps failing across restarts ("": in memory)
	at      string // and the last minute handled
	wg      sync.WaitGroup
}

// maxCatchUp bounds how far back a late tick looks for due minutes.
const maxCatchUp = 10 * time.Minute

// newCronRunner starts after started's minute: a job due in that minute may
// have run just before a restart, so it is not run again.
func newCronRunner(jobs release.JobRunner, put func([]release.Event) error, started time.Time) *cronRunner {
	return &cronRunner{jobs: jobs, put: put, last: started.Truncate(time.Minute),
		running: map[string]bool{}, skipped: map[string]time.Time{}, failing: map[string]bool{}}
}

// tick starts the jobs due in any minute since the last tick (a late tick
// loses none, up to maxCatchUp); a job due in several runs once.
func (c *cronRunner) tick(ctx context.Context, now time.Time, services []plan.Service) {
	minute := now.Truncate(time.Minute)
	if c.last.Sub(minute) > 5*time.Minute { // the clock was ahead and has been set right
		c.last = minute.Add(-time.Minute)
	}
	if !minute.After(c.last) {
		return
	}
	from := c.last.Add(time.Minute)
	switch {
	case c.last.IsZero(): // no start time: this minute only
		from = minute
	case minute.Sub(from) > maxCatchUp:
		from = minute.Add(-maxCatchUp)
	}
	missed := c.last.Add(time.Minute) // before from: too long ago to catch up
	if c.last.IsZero() || minute.Sub(missed) > 7*24*time.Hour {
		missed = from
	}
	c.last = minute
	_ = saveJSON(c.at, minute) // at worst a minute is handled again after a crash
	c.forget(services)
	for _, s := range services {
		if s.Stable == nil {
			continue
		}
		for _, job := range s.Cron {
			sched, err := cron.Parse(job.Schedule)
			if err != nil {
				continue // the plan was validated; a schedule that does not parse never runs
			}
			loc, err := time.LoadLocation(job.Timezone)
			if err != nil {
				continue
			}
			for m := from; !m.After(minute); m = m.Add(time.Minute) {
				if sched.Due(m, loc) {
					c.start(ctx, s, job, now)
					break
				}
			}
			c.missed(s, job, sched, loc, missed, from)
		}
	}
}

// missed says that a job did not run because the server or the agent was away.
// One that runs every few minutes is not worth a word: it runs again soon.
func (c *cronRunner) missed(s plan.Service, job plan.CronJob, sched cron.Schedule, loc *time.Location, from, to time.Time) {
	var first time.Time
	for m := from; m.Before(to) && first.IsZero(); m = m.Add(time.Minute) {
		if sched.Due(m, loc) {
			first = m
		}
	}
	if first.IsZero() {
		return
	}
	n := 0 // a day
	for m := first; m.Before(first.Add(24 * time.Hour)); m = m.Add(time.Minute) {
		if sched.Due(m, loc) {
			n++
		}
	}
	if n > 4 {
		return
	}
	c.event(s, job, KindCronSkipped, fmt.Sprintf("cron %s of %s did not run at %s: Zyphron was not running then. It runs again when it is next due",
		job.Name, s.ID(), first.In(loc).Format("15:04 on 2 January")))
}

// keepIn keeps what must survive a restart in dir. Jobs that became due while
// the agent was away for a moment (an update) then still run.
func (c *cronRunner) keepIn(dir string) {
	c.path, c.at = filepath.Join(dir, "cron.json"), filepath.Join(dir, "cron-last.json")
	if err := loadJSON(c.path, &c.failing); err != nil || c.failing == nil {
		c.failing = map[string]bool{}
	}
	var last time.Time
	if err := loadJSON(c.at, &last); err == nil && !last.IsZero() && last.Before(c.last) {
		c.last = last
	}
}

// busy names a job that runs ("" for none).
func (c *cronRunner) busy() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.running {
		return key
	}
	return ""
}

// sweep ends what an agent that was killed left running: nobody waits for its
// result, and the next run would start beside it.
func (c *cronRunner) sweep(ctx context.Context, rt runtime.Runtime) {
	obs, err := rt.List(ctx)
	if err != nil {
		return
	}
	for _, o := range obs {
		key := o.Labels[LabelCron]
		if key == "" {
			continue
		}
		if o.Running {
			_ = rt.Stop(ctx, o.ID, 10*time.Second)
		}
		if rt.Remove(ctx, o.ID) != nil {
			continue
		}
		id, name, _ := strings.Cut(key, "/")
		c.mu.Lock()
		was := c.failing[key]
		c.failing[key] = true
		_ = saveJSON(c.path, c.failing)
		c.mu.Unlock()
		if !was {
			now := time.Now().UTC()
			_ = c.put([]release.Event{{ID: fmt.Sprintf("cron-%s-%s-cut-%d", id, name, now.UnixNano()), Service: id, Kind: KindCronFailed, Subject: name,
				Message: fmt.Sprintf("cron %s of %s was cut off: Zyphron's agent or the server stopped while it ran", name, id), At: now}})
		}
	}
}

// forget closes the failures of jobs that are no longer in the plan: they will
// never pass again.
func (c *cronRunner) forget(services []plan.Service) {
	c.mu.Lock()
	var evs []release.Event
	now := time.Now().UTC()
	for key := range c.failing {
		id, name, _ := strings.Cut(key, "/")
		if c.running[key] || slices.ContainsFunc(services, func(s plan.Service) bool {
			return s.ID() == id && slices.ContainsFunc(s.Cron, func(j plan.CronJob) bool { return j.Name == name })
		}) {
			continue
		}
		delete(c.failing, key)
		evs = append(evs, release.Event{ID: fmt.Sprintf("cron-%s-%s-gone-%d", id, name, now.UnixNano()), Service: id, Kind: KindCronFailed + ".resolved",
			Subject: name, Message: fmt.Sprintf("cron %s of %s was removed", name, id), At: now})
	}
	if len(evs) > 0 {
		_ = saveJSON(c.path, c.failing)
	}
	c.mu.Unlock()
	if len(evs) > 0 {
		_ = c.put(evs)
	}
}

func (c *cronRunner) start(ctx context.Context, s plan.Service, job plan.CronJob, now time.Time) {
	key := s.ID() + "/" + job.Name
	c.mu.Lock()
	if c.running == nil {
		c.running, c.skipped, c.failing = map[string]bool{}, map[string]time.Time{}, map[string]bool{}
	}
	if c.running[key] {
		last, ok := c.skipped[key]
		report := !ok || now.Sub(last) >= 24*time.Hour // a job that always takes longer is no news
		if report {
			c.skipped[key] = now
		}
		c.mu.Unlock()
		if report {
			c.event(s, job, KindCronSkipped, fmt.Sprintf("cron %s of %s did not start: its previous run is still going "+
				"(runs that are due meanwhile are skipped)", job.Name, s.ID()))
		}
		return
	}
	c.running[key] = true
	c.mu.Unlock()

	rj := release.ContainerJob(s.Stable.Container, job.Command)
	rj.MemoryMB, rj.CPUs = s.Stable.Container.MemoryMB, s.Stable.Container.CPUs
	rj.Labels = map[string]string{LabelCron: key}
	timeout := defaultCronTimeout
	if job.TimeoutSec > 0 {
		timeout = time.Duration(job.TimeoutSec) * time.Second
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		jctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		out := &tailBuffer{max: 2048}
		code, err := c.jobs.RunJob(jctx, rj, nil, out, out)
		failed := err != nil || code != 0
		c.mu.Lock()
		delete(c.running, key)
		was := c.failing[key]
		if failed {
			c.failing[key] = true
		} else {
			delete(c.failing, key)
		}
		_ = saveJSON(c.path, c.failing) // at worst a failure is reported again
		c.mu.Unlock()
		switch {
		case failed && !was:
			why := fmt.Sprintf("exit %d", code)
			if jctx.Err() == context.DeadlineExceeded {
				why = "stopped after " + timeout.String()
			} else if ctx.Err() != nil {
				why = "cut off: Zyphron's agent stopped"
			} else if err != nil {
				why = err.Error()
			}
			c.event(s, job, KindCronFailed, fmt.Sprintf("cron %s of %s failed (%s); its last output:\n%s", job.Name, s.ID(), why, out.String()))
		case !failed && was:
			c.event(s, job, KindCronFailed+".resolved", fmt.Sprintf("cron %s of %s passes again", job.Name, s.ID()))
		}
	}()
}

func (c *cronRunner) event(s plan.Service, job plan.CronJob, kind, msg string) {
	now := time.Now().UTC()
	id := fmt.Sprintf("cron-%s-%s-%s-%d", s.ID(), job.Name, kind, now.UnixNano())
	_ = c.put([]release.Event{{ID: id, Service: s.ID(), Kind: kind, Subject: job.Name, Message: msg, At: now}})
}

// wait waits for the running jobs (tests, shutdown).
func (c *cronRunner) wait() { c.wg.Wait() }

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}
