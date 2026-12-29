//go:build integration

package db

import (
	"bytes"
	"context"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// Service env (app secrets) is sealed at rest: neither the env column nor a
// backup of the database holds it in the clear.
func TestServiceEnvSealedAtRest(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	// Written before the server had a master key: plain.
	if err := d.PutService(ctx, "shop", compile.Service{Name: "old", Env: map[string]string{"TOKEN": "plain-old-value"}}); err != nil {
		t.Fatal(err)
	}
	d.UseSealer(box(t))
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Env: map[string]string{"TOKEN": "sup3r-s3cret"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := d.SealPlainEnv(ctx); err != nil || n != 1 {
		t.Fatalf("sealed %d plain rows, %v", n, err)
	}
	rows, err := d.pool.Query(ctx, `select name, env::text, coalesce(env_sealed, '') from services`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name, env string
		var sealed []byte
		if err := rows.Scan(&name, &env, &sealed); err != nil {
			t.Fatal(err)
		}
		if env != "{}" || len(sealed) == 0 || bytes.Contains(sealed, []byte("s3cr3t")) || bytes.Contains(sealed, []byte("plain-old")) {
			t.Fatalf("%s at rest: env %s, sealed %q", name, env, sealed)
		}
	}
	rows.Close()
	snap, err := d.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range snap.Projects[0].Services {
		got[s.Name] = s.Env["TOKEN"]
	}
	if got["web"] != "sup3r-s3cret" || got["old"] != "plain-old-value" {
		t.Fatalf("env read back %v", got)
	}
	// Without the key the server refuses to guess.
	d.UseSealer(nil)
	if _, err := d.Snapshot(ctx); err == nil {
		t.Fatal("sealed env read without the master key")
	}
}

// Nor do the stored plans, which carry every app's env, or an adopted
// container's spec: not the ones from before they were sealed either. While the
// server itself is being released they are stored as its previous version reads
// them, and sealed afterwards.
func TestStoredPlansSealedAtRest(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	clear := func() (n int) {
		t.Helper()
		if err := d.pool.QueryRow(ctx, `select (select count(*) from plan_revisions where body::text like '%s3cret%')
			+ (select count(*) from adopted where spec::text like '%s3cret%')
			+ (select count(*) from agent_status where body::text like '%s3cret%')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := d.Adopt(ctx, "shop", plan.Adopted{Name: "legacy-db-1"}); err != nil {
		t.Fatal(err)
	}
	seen := map[string]plan.ObservedAdopted{"legacy-db-1": {ID: "abc", Spec: *secretPlan().Adopted[0].Spec}}
	if _, err := d.RecordAdopted(ctx, seen); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordAgentStatus(ctx, plan.Status{Adopted: seen}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PutPlan(ctx, secretPlan()); err != nil {
		t.Fatal(err)
	}
	if n := clear(); n != 2 {
		t.Fatalf("%d rows in the clear before there is a key, want the plan and the adopted container", n)
	}
	d.UseSealer(box(t))
	if n, err := d.SealStored(ctx); err != nil || n != 2 || clear() != 0 {
		t.Fatalf("sealed %d rows (%v), %d in the clear", n, err, clear())
	}
	if n, err := d.SealStored(ctx); err != nil || n != 0 {
		t.Fatalf("a second time: %d, %v", n, err)
	}
	read := func() {
		t.Helper()
		p, err := d.LatestPlan(ctx)
		if err != nil || p.Services[0].Candidate.Container.Env["STRIPE_KEY"] != "s3cret-r2" || p.Adopted[0].Spec.Env[0] != "POSTGRES_INITDB_ARGS=s3cret-db" {
			t.Fatalf("read back %+v %v", p, err)
		}
	}
	read()
	if list, err := d.ListAdopted(ctx, "shop"); err != nil || list[0].Spec == nil || len(list[0].Spec.Env) != 1 {
		t.Fatalf("adopted %+v %v", list, err)
	}
	if changed, err := d.RecordAdopted(ctx, seen); err != nil || changed {
		t.Fatalf("a sealed spec was recorded again: %v %v", changed, err)
	}
	if _, err := d.PutPlan(ctx, secretPlan()); err != nil || clear() != 0 {
		t.Fatalf("a new plan is in the clear (%v)", err)
	}

	if err := d.CreateProject(ctx, compile.SelfProject); err != nil {
		t.Fatal(err)
	}
	if err := d.PutService(ctx, compile.SelfProject, compile.Service{Name: compile.SelfService, Port: 7800}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateRelease(ctx, compile.SelfProject, compile.SelfService, "zyphron:2", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.PutPlan(ctx, secretPlan()); err != nil || clear() != 1 {
		t.Fatalf("the previous server cannot read this plan (%v)", err)
	}
	if n, err := d.SealStored(ctx); err != nil || n != 0 {
		t.Fatalf("sealed %d rows under the previous server, %v", n, err)
	}
	read()
}
