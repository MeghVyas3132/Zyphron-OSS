package agent

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

type cronJobs struct {
	mu      sync.Mutex
	ran     []runtime.Job
	code    int
	release chan struct{} // nil: return at once
}

func (c *cronJobs) RunJob(ctx context.Context, j runtime.Job, _ io.Reader, stdout, _ io.Writer) (int, error) {
	c.mu.Lock()
	c.ran = append(c.ran, j)
	code, wait := c.code, c.release
	c.mu.Unlock()
	_, _ = io.WriteString(stdout, "line 1\nfailed: no such table\n")
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	return code, nil
}

func (c *cronJobs) count() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.ran) }

func cronService(jobs ...plan.CronJob) plan.Service {
	return plan.Service{Project: "shop", Name: "web", Port: 8080, Cron: jobs,
		Stable: &plan.Version{ReleaseID: "r1", Container: plan.Container{Image: "web:1", Env: map[string]string{"DB": "x"},
			Networks: []string{"zyphron", "legacy_default"}, MemoryMB: 256}}}
}

type eventLog struct {
	mu  sync.Mutex
	evs []release.Event
}

func (e *eventLog) put(evs []release.Event) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.evs = append(e.evs, evs...)
	return nil
}

func (e *eventLog) kinds() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var k []string
	for _, ev := range e.evs {
		k = append(k, ev.Kind)
	}
	return k
}

func waitCount(t *testing.T, what string, f func() int, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d, want %d", what, f(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A job runs once in each minute its schedule matches, in the stable
// version's image, env and networks; a minute seen twice runs nothing more.
func TestCronRunsOnSchedule(t *testing.T) {
	jobs, log := &cronJobs{}, &eventLog{}
	c := newCronRunner(jobs, log.put, time.Time{})
	svc := []plan.Service{cronService(plan.CronJob{Name: "cleanup", Schedule: "*/5 * * * *", Command: []string{"app", "cleanup"}})}
	ctx := context.Background()
	base := time.Date(2026, 12, 8, 10, 4, 0, 0, time.UTC)
	c.tick(ctx, base, svc)                  // 10:04: no
	c.tick(ctx, base.Add(time.Minute), svc) // 10:05: yes
	c.wait()
	c.tick(ctx, base.Add(time.Minute+30*time.Second), svc) // 10:05 again: no
	c.tick(ctx, base.Add(6*time.Minute), svc)              // 10:10: yes
	c.wait()
	if jobs.count() != 2 {
		t.Fatalf("ran %d times", jobs.count())
	}
	j := jobs.ran[0]
	if j.Image != "web:1" || j.Env["DB"] != "x" || j.Network != "zyphron" || len(j.Networks) != 1 || j.MemoryMB != 256 ||
		strings.Join(j.Cmd, " ") != "app cleanup" || j.Labels[LabelCron] != "shop-web/cleanup" {
		t.Fatalf("job %+v", j)
	}
	if len(log.kinds()) != 0 {
		t.Fatalf("events for passing runs: %v", log.kinds())
	}
}

// A failing job is reported once with its output, and once when it passes
// again; a run still going when the next is due is skipped, and said.
func TestCronFailureAndOverlap(t *testing.T) {
	jobs, log := &cronJobs{code: 1}, &eventLog{}
	c := newCronRunner(jobs, log.put, time.Time{})
	svc := []plan.Service{cronService(plan.CronJob{Name: "sync", Schedule: "* * * * *", Command: []string{"sync"}})}
	ctx := context.Background()
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	c.tick(ctx, t0, svc)
	c.wait()
	c.tick(ctx, t0.Add(time.Minute), svc)
	c.wait()
	if k := log.kinds(); len(k) != 1 || k[0] != KindCronFailed {
		t.Fatalf("after two failures: %v", k)
	}
	if !strings.Contains(log.evs[0].Message, "no such table") || log.evs[0].Service != "shop-web" {
		t.Fatalf("failure event %+v", log.evs[0])
	}
	jobs.mu.Lock()
	jobs.code = 0
	jobs.release = make(chan struct{})
	jobs.mu.Unlock()
	c.tick(ctx, t0.Add(2*time.Minute), svc) // runs, and hangs
	waitCount(t, "runs", jobs.count, 3)
	c.tick(ctx, t0.Add(3*time.Minute), svc) // still running: skipped
	close(jobs.release)
	c.wait()
	if jobs.count() != 3 {
		t.Fatalf("an overlapping run started: %d runs", jobs.count())
	}
	if k := log.kinds(); len(k) != 3 || k[1] != KindCronSkipped || k[2] != KindCronFailed+".resolved" {
		t.Fatalf("events %v", k)
	}
}

// No stable version yet, or a preview: nothing runs. A schedule is read in
// its timezone.
func TestCronStableOnlyAndTimezone(t *testing.T) {
	jobs, log := &cronJobs{}, &eventLog{}
	c := newCronRunner(jobs, log.put, time.Time{})
	noStable := cronService(plan.CronJob{Name: "a", Schedule: "* * * * *", Command: []string{"a"}})
	noStable.Stable = nil
	ist := cronService(plan.CronJob{Name: "morning", Schedule: "30 9 * * *", Command: []string{"report"}, Timezone: "Asia/Kolkata"})
	c.tick(context.Background(), time.Date(2026, 12, 8, 4, 0, 0, 0, time.UTC), []plan.Service{noStable, ist}) // 09:30 in Kolkata
	c.wait()
	if jobs.count() != 1 || jobs.ran[0].Cmd[0] != "report" {
		t.Fatalf("ran %+v", jobs.ran)
	}
}

// A tick that comes late (the loop was busy) still runs a job whose minute
// passed meanwhile, once; a runner started inside a job's minute does not
// run it again (it may have run just before a restart).
func TestCronLateTickAndRestart(t *testing.T) {
	jobs, log := &cronJobs{}, &eventLog{}
	daily := []plan.Service{cronService(plan.CronJob{Name: "nightly", Schedule: "0 3 * * *", Command: []string{"n"}})}
	ctx := context.Background()
	c := newCronRunner(jobs, log.put, time.Date(2026, 12, 8, 2, 59, 55, 0, time.UTC))
	c.tick(ctx, time.Date(2026, 12, 8, 3, 2, 5, 0, time.UTC), daily) // 03:00 passed while busy
	c.wait()
	if jobs.count() != 1 {
		t.Fatalf("late tick ran %d times", jobs.count())
	}
	every := []plan.Service{cronService(plan.CronJob{Name: "each", Schedule: "* * * * *", Command: []string{"e"}})}
	c.tick(ctx, time.Date(2026, 12, 8, 3, 6, 0, 0, time.UTC), every) // 4 minutes missed: one run, not four
	c.wait()
	if jobs.count() != 2 {
		t.Fatalf("missed minutes ran %d times", jobs.count()-1)
	}

	restarted := newCronRunner(jobs, log.put, time.Date(2026, 12, 9, 3, 0, 20, 0, time.UTC))
	restarted.tick(ctx, time.Date(2026, 12, 9, 3, 0, 30, 0, time.UTC), daily)
	restarted.wait()
	if jobs.count() != 2 {
		t.Fatal("a runner started at 03:00 ran the 03:00 job")
	}
}

// A run lasting several minutes of a job due every minute is reported as
// skipped once, not every minute.
func TestCronSkippedReportedOnce(t *testing.T) {
	jobs, log := &cronJobs{release: make(chan struct{})}, &eventLog{}
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	c := newCronRunner(jobs, log.put, t0.Add(-time.Minute))
	svc := []plan.Service{cronService(plan.CronJob{Name: "slow", Schedule: "* * * * *", Command: []string{"s"}})}
	for i := range 5 {
		c.tick(context.Background(), t0.Add(time.Duration(i)*time.Minute), svc)
		waitCount(t, "runs", jobs.count, 1)
	}
	close(jobs.release)
	c.wait()
	if k := log.kinds(); len(k) != 1 || k[0] != KindCronSkipped {
		t.Fatalf("events %v", k)
	}
}

// A job removed while it was failing is no open problem, and one added later
// under its name is reported afresh.
func TestCronRemovedWhileFailing(t *testing.T) {
	jobs, log := &cronJobs{code: 1}, &eventLog{}
	at := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	c := newCronRunner(jobs, log.put, at)
	svc := cronService(plan.CronJob{Name: "clean", Schedule: "* * * * *", Command: []string{"x"}})
	for i, services := range [][]plan.Service{{svc}, {svc}, {cronService()}, {svc}} {
		c.tick(context.Background(), at.Add(time.Duration(i+1)*time.Minute), services)
		c.wait()
	}
	if got := strings.Join(log.kinds(), " "); got != "cron.failed cron.failed.resolved cron.failed" {
		t.Fatal(got)
	}
}
