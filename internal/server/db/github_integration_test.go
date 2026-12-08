//go:build integration

package db

import (
	"context"
	"errors"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func TestRepoLinks(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"web", "worker"} {
		if err := d.PutService(ctx, "shop", compile.Service{Name: name, Port: 8080, Replicas: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.LinkRepo(ctx, "shop", "web", "Acme/Shop", "main"); err != nil {
		t.Fatal(err)
	}
	if err := d.LinkRepo(ctx, "shop", "worker", "acme/shop", "release"); err != nil {
		t.Fatal(err)
	}
	if err := d.LinkRepo(ctx, "shop", "nope", "acme/shop", "main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown service: %v", err)
	}
	links, err := d.LinksForRepo(ctx, "ACME/shop") // GitHub names ignore case
	if err != nil || len(links) != 2 || links[0] != (RepoLink{Project: "shop", Service: "web", Repo: "Acme/Shop", Branch: "main"}) ||
		links[1].Branch != "release" {
		t.Fatalf("links %+v, %v", links, err)
	}
	// Changing the service's settings keeps the link.
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: 9090, Replicas: 2}); err != nil {
		t.Fatal(err)
	}
	if links, _ := d.LinksForRepo(ctx, "acme/shop"); len(links) != 2 {
		t.Fatalf("links after services set: %+v", links)
	}
	if err := d.LinkRepo(ctx, "shop", "web", "", ""); err != nil { // unlink
		t.Fatal(err)
	}
	if links, _ := d.LinksForRepo(ctx, "acme/shop"); len(links) != 1 || links[0].Service != "worker" {
		t.Fatalf("links after unlink: %+v", links)
	}
	if repo, branch, err := d.RepoFor(ctx, "shop", "worker"); err != nil || repo != "acme/shop" || branch != "release" {
		t.Fatalf("repo for worker: %q %q %v", repo, branch, err)
	}
	if repo, _, err := d.RepoFor(ctx, "shop", "web"); err != nil || repo != "" {
		t.Fatalf("repo for an unlinked service: %q %v", repo, err)
	}
	if _, _, err := d.RepoFor(ctx, "shop", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repo for an unknown service: %v", err)
	}
}

func TestFirstDelivery(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	for i, want := range []bool{true, false, false} {
		if first, err := d.FirstDelivery(ctx, "d-1"); err != nil || first != want {
			t.Fatalf("delivery %d: %v, %v", i, first, err)
		}
	}
	if first, _ := d.FirstDelivery(ctx, "d-2"); !first {
		t.Fatal("another delivery seen as a repeat")
	}
	// A forgotten delivery (its handling failed) is new again.
	if err := d.ForgetDelivery(ctx, "d-1"); err != nil {
		t.Fatal(err)
	}
	if first, _ := d.FirstDelivery(ctx, "d-1"); !first {
		t.Fatal("a forgotten delivery seen as a repeat")
	}
}

func TestGitHubDeployments(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if _, _, _, err := d.Deployment(ctx, "r1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown release: %v", err)
	}
	if err := d.PutDeployment(ctx, "r1", "acme/shop", 7, 1234); err != nil {
		t.Fatal(err)
	}
	if repo, inst, id, err := d.Deployment(ctx, "r1"); err != nil || repo != "acme/shop" || inst != 7 || id != 1234 {
		t.Fatalf("deployment %q %d %d %v", repo, inst, id, err)
	}
	if err := d.PutDeployment(ctx, "r1", "acme/shop", 7, 99); err != nil { // a retry keeps the first
		t.Fatal(err)
	}
	if _, _, id, _ := d.Deployment(ctx, "r1"); id != 1234 {
		t.Fatalf("deployment replaced: %d", id)
	}
}

func TestPreviewServices(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: 8080, Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.PutService(ctx, "shop", compile.Service{Name: "pr1-x", Port: 8080, Replicas: 1}); !errors.Is(err, compile.ErrInvalid) {
		t.Fatalf("a service named like a preview: %v", err)
	}
	pv := compile.Service{Name: "pr12-web", PreviewPR: 12, PreviewOf: "web", Port: 8080, Replicas: 1, MemoryMB: 256}
	if err := d.PutService(ctx, "shop", pv); err != nil {
		t.Fatal(err)
	}
	snap, err := d.Snapshot(ctx)
	if err != nil || len(snap.Projects[0].Services) != 2 {
		t.Fatalf("snapshot %+v, %v", snap, err)
	}
	if s := snap.Projects[0].Services[1]; s.Name != "pr12-web" || s.PreviewPR != 12 || s.PreviewOf != "web" {
		t.Fatalf("preview %+v", s)
	}
	if s := snap.Projects[0].Services[0]; s.PreviewPR != 0 || s.PreviewOf != "" {
		t.Fatalf("production %+v", s)
	}
	if _, err := d.CreateRelease(ctx, "shop", "pr12-web", "img:1", "blue-green"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteService(ctx, "shop", "pr12-web"); err != nil {
		t.Fatal(err)
	}
	if snap, _ := d.Snapshot(ctx); len(snap.Projects[0].Services) != 1 {
		t.Fatalf("after delete %+v", snap.Projects[0].Services)
	}
	if err := d.DeleteService(ctx, "shop", "pr12-web"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
}
