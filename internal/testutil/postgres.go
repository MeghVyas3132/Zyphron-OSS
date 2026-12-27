//go:build integration

// Package testutil starts real dependencies for integration tests.
package testutil

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// FreePort returns a TCP port that was free a moment ago on 127.0.0.1.
func FreePort(t testing.TB) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// StartPostgres runs a throwaway postgres:17-alpine and returns its URL. The
// container is removed when the test ends.
func StartPostgres(t testing.TB) (url string, containerName string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const image = "postgres:17-alpine"
	if err := rt.Pull(ctx, image); err != nil {
		t.Fatal(err)
	}
	// Another package's tests may take the free port first: then try another.
	var port int
	for try := 1; ; try++ {
		port = FreePort(t)
		containerName = fmt.Sprintf("zy-it-pg-%d", port)
		id, err := rt.Create(ctx, plan.Container{Service: "pg", Name: containerName, Image: image,
			Env:   map[string]string{"POSTGRES_PASSWORD": "test", "POSTGRES_USER": "zyphron", "POSTGRES_DB": "zyphron"},
			Ports: []plan.Port{{HostIP: "127.0.0.1", Host: port, Container: 5432}}}, map[string]string{"art.zyphron.test": "pg"})
		if err == nil {
			t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
			err = rt.Start(ctx, id)
		}
		if err == nil {
			break
		}
		if try == 5 {
			t.Fatal(err)
		}
	}
	url = fmt.Sprintf("postgres://zyphron:test@127.0.0.1:%d/zyphron?sslmode=disable", port)
	for {
		conn, err := pgx.Connect(ctx, url)
		if err == nil {
			var one int
			err = conn.QueryRow(ctx, "select 1").Scan(&one)
			_ = conn.Close(ctx)
			if err == nil {
				return url, containerName
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("postgres never became ready: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
	}
}
