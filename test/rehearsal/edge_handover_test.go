//go:build rehearsal

// Package rehearsal rehearses risky production steps inside Docker-in-Docker.
package rehearsal

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const caddyImage = "caddy:2.11-alpine"

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// edge.sh inside a Docker host of its own: the switch, the finish and the undo
// under HTTP/1.1, HTTP/2 and HTTP/3 load over IPv4 and IPv6, with no failed
// request and every visitor's own address reaching the site.
func TestEdgeHandover(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found")
	}
	_, file, _, _ := runtime.Caller(0)
	here := filepath.Dir(file)

	visitor := filepath.Join(t.TempDir(), "visitor")
	arch := strings.TrimSpace(sh(t, "docker", "version", "-f", "{{.Server.Arch}}"))
	build := exec.Command("go", "build", "-o", visitor, ".")
	build.Dir = filepath.Join(here, "visitor")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the visitor: %v\n%s", err, out)
	}

	dind := fmt.Sprintf("zy-rehearsal-dind-%d", time.Now().UnixNano())
	sh(t, "docker", "run", "-d", "--privileged", "--name", dind, "-e", "DOCKER_TLS_CERTDIR=",
		"--sysctl", "net.ipv6.conf.all.disable_ipv6=0", "docker:29-dind")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", dind).Run() })
	for deadline := time.Now().Add(time.Minute); exec.Command("docker", "exec", dind, "docker", "info").Run() != nil; time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatal("dockerd inside dind never came up")
		}
	}
	sh(t, "docker", "exec", dind, "apk", "add", "-q", "--no-cache", "bash", "curl", "iproute2", "conntrack-tools")
	sh(t, "docker", "pull", "-q", caddyImage)
	sh(t, "sh", "-c", fmt.Sprintf("docker save %s | docker exec -i %s docker load -q", caddyImage, dind))
	for _, f := range []string{visitor, filepath.Join(here, "edge.sh"), filepath.Join(here, "..", "..", "deploy", "edge-handover", "handover.sh")} {
		sh(t, "docker", "cp", f, dind+":/"+filepath.Base(f))
	}
	t.Log(sh(t, "docker", "exec", "-e", "CADDY="+caddyImage, dind, "bash", "/edge.sh", "/handover.sh", "/visitor"))
}
