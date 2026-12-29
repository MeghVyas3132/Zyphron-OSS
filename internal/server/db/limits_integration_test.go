//go:build integration

package db

import (
	"context"
	"errors"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func TestStackAndMemoryLimits(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: 3000, MaxMemoryMB: 2048}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDetected(ctx, "shop", "web", "nextjs", 0); err != nil {
		t.Fatal(err)
	}
	// Setting the service again keeps the stack its build recorded.
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: 3000, MaxMemoryMB: 2048}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetMemory(ctx, "shop", "web", 768, 4096); err != nil {
		t.Fatal(err)
	}
	snap, err := d.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s := snap.Projects[0].Services[0]
	if s.Stack != "nextjs" || s.MaxMemoryMB != 2048 || s.MemoryMB != 768 {
		t.Fatalf("service %+v", s)
	}
	if err := d.SetDetected(ctx, "shop", "nope", "go", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown service: %v", err)
	}
	if err := d.SetMemory(ctx, "shop", "nope", 512, 2048); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown service: %v", err)
	}
}

// A port the owner sets is no longer the build's to choose.
func TestOwnersPortStays(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	put := func(port, memory int) {
		t.Helper()
		if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: port, MemoryMB: memory}); err != nil {
			t.Fatal(err)
		}
	}
	put(0, 0)
	if err := d.AutoPort(ctx, "shop", "web"); err != nil {
		t.Fatal(err)
	}
	put(0, 256) // another setting leaves it to the build
	for _, step := range []struct{ detected, want int }{{0, 0}, {3000, 8080}} {
		if err := d.SetDetected(ctx, "shop", "web", "nextjs", step.detected); err != nil {
			t.Fatal(err)
		}
		if got := service(t, d, "shop", "web").Port; got != step.want {
			t.Fatalf("port %d after a build with %d, want %d", got, step.detected, step.want)
		}
		put(8080, 256)
	}
}
