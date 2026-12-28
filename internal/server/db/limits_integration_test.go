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
