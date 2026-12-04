//go:build integration

package testutil

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/moby/buildkit/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// StartBuildKit runs rootless buildkitd (image) on network with the options
// deploy/system.yaml gives it, and returns its address from the host
// (tcp://127.0.0.1:port). Removed when the test ends.
func StartBuildKit(t testing.TB, image, network string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	port := FreePort(t)
	c := plan.Container{Service: "buildkit", Name: fmt.Sprintf("zy-it-buildkit-%d", port), Image: image, System: true,
		Networks:    []string{network},
		Command:     []string{"--addr", "tcp://0.0.0.0:1234", "--oci-worker-no-process-sandbox"},
		SecurityOpt: []string{"seccomp=unconfined", "apparmor=" + apparmorProfile(), "systempaths=unconfined"},
		Ports:       []plan.Port{{HostIP: "127.0.0.1", Host: port, Container: 1234}}}
	if err := rt.Pull(ctx, c.Image); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, c, map[string]string{"art.zyphron.test": "buildkit"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("tcp://127.0.0.1:%d", port)
	for {
		c, err := client.New(ctx, addr)
		if err == nil {
			_, err = c.ListWorkers(ctx)
			_ = c.Close()
			if err == nil {
				return addr
			}
		}
		if obs, _ := rt.List(ctx); !runningID(obs, id) {
			t.Fatalf("buildkitd exited: %v\n%s", err, containerLogs(id))
		}
		select {
		case <-ctx.Done():
			t.Fatalf("buildkitd never answered: %v\n%s", err, containerLogs(id))
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// apparmorProfile is the profile deploy/apparmor/zyphron-buildkit defines when
// the host has loaded it (CI sets ZYPHRON_TEST_APPARMOR), else unconfined.
func apparmorProfile() string {
	if p := os.Getenv("ZYPHRON_TEST_APPARMOR"); p != "" {
		return p
	}
	if b, err := os.ReadFile("/sys/kernel/security/apparmor/profiles"); err == nil && strings.Contains(string(b), "zyphron-buildkit") {
		return "zyphron-buildkit"
	}
	return "unconfined"
}

func runningID(obs []runtime.Observed, id string) bool {
	for _, o := range obs {
		if o.ID == id {
			return o.Running
		}
	}
	return false
}

// containerLogs is the container's output, for a failure message.
func containerLogs(id string) string {
	out, err := exec.Command("docker", "logs", "--tail", "60", id).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("(no logs: %v)", err)
	}
	return string(out)
}
