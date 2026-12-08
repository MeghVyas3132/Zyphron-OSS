//go:build integration

package proxy

import (
	"context"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// The agent talks to Caddy over a Unix socket in a host directory, as on a
// server. Docker Desktop cannot share a socket with the host, so Linux only.
func TestCaddyOverUnixSocket(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("a socket in a bind mount needs Docker on Linux")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "zy-caddy-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // a throwaway test dir Caddy (root in its container) writes its socket into
		t.Fatal(err)
	}
	name := "zy-it-caddy-sock-" + time.Now().Format("150405")
	boot := `{"admin":{"listen":"unix//run/s/admin.sock"}}`
	run(t, ctx, rt, plan.Container{Service: "caddy-sock", Name: name, Image: "caddy:2.11-alpine",
		Command: []string{"sh", "-c", "echo '" + boot + "' > /tmp/boot.json && caddy run --config /tmp/boot.json"},
		Volumes: []plan.Mount{{Source: dir, Target: "/run/s"}}})
	sock := filepath.Join(dir, "admin.sock")
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("caddy never created its admin socket")
		}
	}
	// The test runs unprivileged; on a server the agent is root.
	if code, err := rt.Exec(ctx, name, []string{"chmod", "666", "/run/s/admin.sock"}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("chmod socket: %d %v", code, err)
	}

	a := Applier{Client: Client{Admin: "unix://" + sock}, UpstreamAddr: func(s string, p int) string { return s + ":80" },
		Options: Options{AdminListen: "unix//run/s/admin.sock", HTTPPort: 80}}
	routes := []plan.Route{{Hosts: []string{"sock.test"}, Upstreams: []plan.Upstream{{Service: "app", Port: 80, Weight: 1}}}}
	if err := a.Apply(ctx, routes); err != nil {
		t.Fatalf("apply over the socket: %v", err)
	}
	// A reload may re-create the socket (root's again): open it up before reading back.
	var cur []byte
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		_, _ = rt.Exec(ctx, name, []string{"chmod", "666", "/run/s/admin.sock"}, nil, nil, nil)
		if cur, err = a.Client.Current(ctx); err == nil && strings.Contains(string(cur), "sock.test") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("config read back over the socket: %v %s", err, cur)
		}
	}
}
