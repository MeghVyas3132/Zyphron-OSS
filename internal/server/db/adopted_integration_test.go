//go:build integration

package db

import (
	"context"
	"errors"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestAdopted(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	a := plan.Adopted{Name: "legacy-db-1", ComposeProject: "legacy", ComposeService: "db", MemoryMB: 512, Restart: "unless-stopped"}
	if err := d.Adopt(ctx, "shop", a); err != nil {
		t.Fatal(err)
	}
	if err := d.Adopt(ctx, "shop", a); !errors.Is(err, ErrExists) {
		t.Fatalf("adopted twice: %v", err)
	}
	if err := d.Adopt(ctx, "nope", plan.Adopted{Name: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}

	// The first report records id and spec; later ones never replace them
	// (that is what drift is measured against).
	first := map[string]plan.ObservedAdopted{"legacy-db-1": {ID: "abc", Spec: plan.AdoptedSpec{ImageID: "sha256:pg16"}}}
	changed, err := d.RecordAdopted(ctx, first)
	if err != nil || !changed {
		t.Fatalf("first record: %v %v", changed, err)
	}
	later := map[string]plan.ObservedAdopted{"legacy-db-1": {ID: "def", Spec: plan.AdoptedSpec{ImageID: "sha256:pg17"}},
		"unknown": {ID: "zzz"}}
	if changed, err := d.RecordAdopted(ctx, later); err != nil || changed {
		t.Fatalf("later record changed it: %v %v", changed, err)
	}
	list, err := d.ListAdopted(ctx, "shop")
	if err != nil || len(list) != 1 || list[0].ID != "abc" || list[0].Spec == nil || list[0].Spec.ImageID != "sha256:pg16" ||
		list[0].MemoryMB != 512 || list[0].Project != "shop" {
		t.Fatalf("list %+v %v", list, err)
	}
	snap, err := d.Snapshot(ctx)
	if err != nil || len(snap.Projects) != 1 || len(snap.Projects[0].Adopted) != 1 || snap.Projects[0].Adopted[0].ID != "abc" {
		t.Fatalf("snapshot %+v %v", snap, err)
	}

	// Forgetting is only forgetting: the record goes, nothing else.
	if err := d.ForgetAdopted(ctx, "shop", "legacy-db-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.ForgetAdopted(ctx, "shop", "legacy-db-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forgot twice: %v", err)
	}
	if list, _ := d.ListAdopted(ctx, "shop"); len(list) != 0 {
		t.Fatalf("after forget %+v", list)
	}
}
