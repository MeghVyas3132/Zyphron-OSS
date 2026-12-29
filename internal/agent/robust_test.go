package agent

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func TestOutboxKeepsWhatCannotBeStored(t *testing.T) {
	full := errors.New("no space left on device")
	var got []string
	o := &outbox{log: slog.New(slog.DiscardHandler), queue: func(evs []release.Event) error {
		if full != nil {
			return full
		}
		for _, e := range evs {
			got = append(got, e.ID)
		}
		return nil
	}}
	_ = o.put([]release.Event{{ID: "a"}})
	_ = o.put([]release.Event{{ID: "b"}})
	full = nil
	_ = o.put(nil)
	_ = o.put(nil)
	if strings.Join(got, "") != "ab" {
		t.Fatal(got)
	}
}

func cronEvents(evs []release.Event) string {
	var out []string
	for _, e := range evs {
		out = append(out, e.Kind+":"+e.Subject)
	}
	return strings.Join(out, " ")
}

// An update of the agent at the minute a job is due must not lose the job, and
// neither must it run twice. After a long time away the owner hears of it.
func TestCronAcrossARestart(t *testing.T) {
	dir := t.TempDir()
	svc := []plan.Service{cronService(plan.CronJob{Name: "nightly", Schedule: "0 3 * * *", Command: []string{"x"}},
		plan.CronJob{Name: "often", Schedule: "*/10 * * * *", Command: []string{"y"}})}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 9, h, m, 5, 0, time.UTC) }
	begin := func(now time.Time) (*cronRunner, *cronJobs, *eventLog) {
		jobs, log := &cronJobs{}, &eventLog{}
		c := newCronRunner(jobs, log.put, now)
		c.keepIn(dir)
		return c, jobs, log
	}
	c, jobs, _ := begin(at(2, 58))
	c.tick(t.Context(), at(2, 59), svc)
	c.wait()
	if jobs.count() != 0 {
		t.Fatal("ran early")
	}
	c, jobs, _ = begin(at(3, 1))
	c.tick(t.Context(), at(3, 1), svc)
	c.wait()
	if jobs.count() != 2 {
		t.Fatalf("%d runs of the two that were due while the agent restarted", jobs.count())
	}
	c, jobs, log := begin(at(3, 1))
	c.tick(t.Context(), at(3, 2), svc)
	c.wait()
	if jobs.count() != 0 || len(log.evs) != 0 {
		t.Fatalf("again: %d runs, %v", jobs.count(), log.evs)
	}
	c, jobs, log = begin(at(3, 2).AddDate(0, 0, 1).Add(5 * time.Hour))
	c.tick(t.Context(), at(8, 5).AddDate(0, 0, 1), svc)
	c.wait()
	if cronEvents(log.evs) != "cron.skipped:nightly" || jobs.count() != 1 {
		t.Fatalf("after a night away: %s, %d runs", cronEvents(log.evs), jobs.count())
	}
}

func TestCronLeftRunningIsEnded(t *testing.T) {
	rt := runtime.NewFake()
	rt.Add(runtime.Observed{Name: "job", Running: true, Labels: map[string]string{runtime.LabelJob: "true", LabelCron: "shop-web/bill"}})
	log := &eventLog{}
	c := newCronRunner(&cronJobs{}, log.put, time.Time{})
	c.sweep(t.Context(), rt)
	if obs, _ := rt.List(t.Context()); len(obs) != 0 || cronEvents(log.evs) != "cron.failed:bill" {
		t.Fatalf("%v, %s", obs, cronEvents(log.evs))
	}
	if (*cronRunner)(nil).busy() != "" || c.busy() != "" {
		t.Fatal("busy")
	}
}

// What had visitors answers 503 while none of it runs; a first deploy that is
// starting has no route yet.
func TestRouteOfAnAppThatIsDown(t *testing.T) {
	p := plan.Plan{Routes: []plan.Route{{Hosts: []string{"shop.example.test"}, Upstreams: []plan.Upstream{{Service: "shop-web", Port: 80, Weight: 1}}}},
		Services: []plan.Service{{Project: "shop", Name: "web", Port: 80, Stable: &plan.Version{ReleaseID: "r1"}}}}
	for weight, want := range map[int]int{100: 1, 0: 0} {
		rs, err := effectiveRoutes(context.Background(), runtime.NewFake(), p, map[string]map[string]int{"shop-web": {"r1": weight}}, nil)
		if err != nil || len(rs) != want || want == 1 && !rs[0].Down {
			t.Fatalf("weight %d: %+v, %v", weight, rs, err)
		}
	}
}
