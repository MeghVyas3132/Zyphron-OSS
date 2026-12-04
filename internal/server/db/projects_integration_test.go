//go:build integration

package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func service(t *testing.T, d *DB, project, name string) compile.Service {
	t.Helper()
	snap, err := d.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			if p.Name == project && s.Name == name {
				return s
			}
		}
	}
	t.Fatalf("service %s/%s not in snapshot %+v", project, name, snap)
	return compile.Service{}
}

func TestProjectsCRUDAndEventsIdempotent(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateProject(ctx, "demo"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate project: %v", err)
	}
	if err := d.CreateProject(ctx, "Not_A_Label"); err == nil {
		t.Fatal("invalid project name accepted")
	}
	pol := plan.DefaultReleasePolicy()
	pol.StepHold = plan.Duration(time.Minute)
	cfg := compile.Service{Name: "web", Port: 8080, Replicas: 2, Strategy: plan.StrategyCanary, Policy: &pol,
		Env: map[string]string{"A": "1"}, MemoryMB: 512, CPUs: 0.5, HealthPath: "/healthz",
		Hosts: []string{"www.example.com"}, ReleaseCommand: []string{"migrate"}}
	if err := d.PutService(ctx, "demo", cfg); err != nil {
		t.Fatal(err)
	}
	if err := d.PutService(ctx, "nope", cfg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("service in a missing project: %v", err)
	}
	got := service(t, d, "demo", "web")
	if got.Port != 8080 || got.Replicas != 2 || got.Strategy != plan.StrategyCanary || got.Policy.StepHold != pol.StepHold ||
		got.Env["A"] != "1" || got.MemoryMB != 512 || got.CPUs != 0.5 || got.HealthPath != "/healthz" ||
		got.Hosts[0] != "www.example.com" || got.ReleaseCommand[0] != "migrate" || got.Stable != nil || got.Candidate != nil {
		t.Fatalf("service round trip: %+v", got)
	}

	r1, err := d.CreateRelease(ctx, "demo", "web", "web:1", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := service(t, d, "demo", "web"); got.Candidate == nil || got.Candidate.ID != r1 || got.Candidate.Image != "web:1" {
		t.Fatalf("candidate after release: %+v", got.Candidate)
	}
	promoted := release.Event{ID: "demo-web-" + r1 + "-9", Service: "demo-web", Release: r1, Kind: release.KindPromoted,
		Message: "first deploy", At: time.Now()}
	for range 2 {
		if _, err := d.RecordEvents(ctx, []release.Event{promoted}); err != nil {
			t.Fatal(err)
		}
	}
	if got := service(t, d, "demo", "web"); got.Stable == nil || got.Stable.ID != r1 || got.Candidate != nil {
		t.Fatalf("after promotion: stable %+v candidate %+v", got.Stable, got.Candidate)
	}

	r2, _ := d.CreateRelease(ctx, "demo", "web", "web:2", "")
	r3, _ := d.CreateRelease(ctx, "demo", "web", "web:3", "") // supersedes r2
	if got := service(t, d, "demo", "web"); got.Candidate == nil || got.Candidate.ID != r3 {
		t.Fatalf("newest release is not the candidate: %+v", got.Candidate)
	}
	if st, _ := d.ReleaseStatus(ctx, r2); st != StatusSuperseded {
		t.Fatalf("r2 status = %q", st)
	}
	// A late rollback of the superseded release changes nothing...
	_, _ = d.RecordEvents(ctx, []release.Event{{ID: "demo-web-" + r2 + "-4", Service: "demo-web", Release: r2, Kind: release.KindRolledBack, Message: "late", At: time.Now()}})
	if st, _ := d.ReleaseStatus(ctx, r2); st != StatusSuperseded {
		t.Fatalf("late rollback revived r2: %q", st)
	}
	// ...but a late promotion is what the agent serves now: r2 becomes stable, and
	// r3 (still releasing) goes over it, as the agent does.
	_, _ = d.RecordEvents(ctx, []release.Event{{ID: "demo-web-" + r2 + "-5", Service: "demo-web", Release: r2, Kind: release.KindPromoted, Message: "late", At: time.Now()}})
	if st, _ := d.ReleaseStatus(ctx, r2); st != StatusPromoted {
		t.Fatalf("late promotion of r2 not recorded: %q", st)
	}
	if got := service(t, d, "demo", "web"); got.Stable == nil || got.Stable.ID != r2 || got.Candidate == nil || got.Candidate.ID != r3 {
		t.Fatalf("after late promotion: stable %+v candidate %+v", got.Stable, got.Candidate)
	}
	_, _ = d.RecordEvents(ctx, []release.Event{{ID: "demo-web-" + r3 + "-4", Service: "demo-web", Release: r3, Kind: release.KindRolledBack,
		Message: "5xx 4.0% > 1.0%", Numbers: map[string]float64{"candidate_error_rate": 0.04}, At: time.Now()}})
	if got := service(t, d, "demo", "web"); got.Stable.ID != r2 || got.Candidate != nil {
		t.Fatalf("after rollback: stable %+v candidate %+v", got.Stable, got.Candidate)
	}
	if st, _ := d.ReleaseStatus(ctx, r3); st != StatusRolledBack {
		t.Fatalf("r3 status = %q", st)
	}

	rev1, err := d.SetAction(ctx, "demo", "web", plan.ActionPause)
	if err != nil {
		t.Fatal(err)
	}
	rev2, _ := d.SetAction(ctx, "demo", "web", plan.ActionResume)
	if got := service(t, d, "demo", "web"); got.Action != plan.ActionResume || got.ActionRevision != rev2 || rev2 <= rev1 {
		t.Fatalf("action = %q/%d (revs %d, %d)", got.Action, got.ActionRevision, rev1, rev2)
	}
	if _, err := d.SetAction(ctx, "demo", "api", plan.ActionPause); !errors.Is(err, ErrNotFound) {
		t.Fatalf("action on a missing service: %v", err)
	}
}
