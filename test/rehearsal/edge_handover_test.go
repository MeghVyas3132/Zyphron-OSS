//go:build rehearsal

// Package rehearsal rehearses risky production steps inside Docker-in-Docker.
package rehearsal

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// load sends requests at a steady rate on a keep-alive client and on a
// new-connection-per-request client, and records failures and who answered.
type load struct {
	url      string
	failures atomic.Int64
	total    atomic.Int64
	mu       sync.Mutex
	last     map[string]string // client -> last body
	errs     []string
}

func (l *load) run(ctx context.Context, name string, c *http.Client, every time.Duration, wg *sync.WaitGroup) {
	defer wg.Done()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		l.total.Add(1)
		resp, err := c.Get(l.url)
		if err != nil {
			l.fail(name, err.Error())
			continue
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			l.fail(name, fmt.Sprintf("status %d", resp.StatusCode))
			continue
		}
		l.mu.Lock()
		l.last[name] = strings.TrimSpace(string(b))
		l.mu.Unlock()
	}
}

func (l *load) fail(name, msg string) {
	l.failures.Add(1)
	l.mu.Lock()
	if len(l.errs) < 10 {
		l.errs = append(l.errs, name+": "+msg)
	}
	l.mu.Unlock()
}

func (l *load) answeredBy(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		l.mu.Lock()
		ok := l.last["keepalive"] == want && l.last["fresh"] == want
		got := fmt.Sprint(l.last)
		l.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("responses never switched to %q: %s", want, got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestEdgeHandoverZeroDowntime(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found")
	}
	_, file, _, _ := runtime.Caller(0)
	scripts := filepath.Join(filepath.Dir(file), "..", "..", "deploy", "edge-handover")

	port, altPort := freePort(t), freePort(t)
	dind := fmt.Sprintf("zy-rehearsal-dind-%d", port)
	sh(t, "docker", "run", "-d", "--privileged", "--name", dind, "-e", "DOCKER_TLS_CERTDIR=",
		"-p", fmt.Sprintf("127.0.0.1:%d:80", port), "-p", fmt.Sprintf("127.0.0.1:%d:8081", altPort), "docker:29-dind")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", dind).Run() })
	in := func(args ...string) string { return sh(t, "docker", append([]string{"exec", dind}, args...)...) }

	deadline := time.Now().Add(60 * time.Second)
	for exec.Command("docker", "exec", dind, "docker", "info").Run() != nil {
		if time.Now().After(deadline) {
			t.Fatal("dockerd inside dind never came up")
		}
		time.Sleep(time.Second)
	}
	in("apk", "add", "--no-cache", "bash", "curl")
	// The same host firewall as the reference server: only 22/80/443 open from outside.
	for _, rule := range [][]string{
		{"-A", "INPUT", "-m", "state", "--state", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
		{"-A", "INPUT", "-p", "icmp", "-j", "ACCEPT"},
		{"-A", "INPUT", "-i", "lo", "-j", "ACCEPT"},
		{"-A", "INPUT", "-p", "tcp", "-m", "state", "--state", "NEW", "--dport", "22", "-j", "ACCEPT"},
		{"-A", "INPUT", "-p", "tcp", "-m", "state", "--state", "NEW", "--dport", "80", "-j", "ACCEPT"},
		{"-A", "INPUT", "-p", "tcp", "-m", "state", "--state", "NEW", "--dport", "443", "-j", "ACCEPT"},
		{"-A", "INPUT", "-j", "REJECT", "--reject-with", "icmp-host-prohibited"},
	} {
		in(append([]string{"iptables"}, rule...)...)
	}
	sh(t, "docker", "pull", "-q", caddyImage)
	sh(t, "sh", "-c", fmt.Sprintf("docker save %s | docker exec -i %s docker load -q", caddyImage, dind))
	sh(t, "docker", "cp", scripts+"/.", dind+":/handover/")

	in("docker", "run", "-d", "--name", "old", "-p", "80:80", caddyImage, "caddy", "respond", "--listen", ":80", "--body", "old")
	in("docker", "run", "-d", "--name", "new", "--network", "host", caddyImage, "caddy", "respond", "--listen", ":8081", "--body", "new")

	l := &load{url: fmt.Sprintf("http://127.0.0.1:%d/", port), last: map[string]string{}}
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go l.run(ctx, "keepalive", &http.Client{Timeout: 5 * time.Second}, 40*time.Millisecond, &wg)
	go l.run(ctx, "fresh", &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}, 40*time.Millisecond, &wg)
	defer func() { stop(); wg.Wait() }()

	l.answeredBy(t, "old")
	altClosed := func(when string) {
		t.Helper()
		c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		if resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/", altPort)); err == nil {
			_ = resp.Body.Close()
			t.Fatalf("%s: the alternate port answered directly from outside (status %d)", when, resp.StatusCode)
		}
	}
	altClosed("before handover")

	// Handover: redirect 80 to the new edge, then stop the old one gracefully.
	t.Log(in("/handover/handover.sh", "8081", "8444"))
	in("/handover/handover.sh", "8081", "8444") // idempotent
	time.Sleep(2 * time.Second)
	l.mu.Lock()
	fresh := l.last["fresh"]
	l.mu.Unlock()
	if f := l.failures.Load(); f != 0 {
		t.Fatalf("switch: %d of %d requests failed: %v", f, l.total.Load(), l.errs)
	}
	if fresh != "new" {
		t.Fatalf("new connections still reach %q while the old edge is up", fresh)
	}
	if n := strings.Count(in("iptables-save"), "zyphron-edge-handover"); n != 6 {
		t.Fatalf("want 6 handover rules after running twice, found %d", n)
	}
	altClosed("after handover")
	in("docker", "stop", "-t", "30", "old")
	l.answeredBy(t, "new")
	time.Sleep(10 * time.Second)
	if f := l.failures.Load(); f != 0 {
		t.Fatalf("handover: %d of %d requests failed: %v", f, l.total.Load(), l.errs)
	}

	// Rollback: the old edge comes back, the rules go, the new edge stops gracefully.
	in("docker", "start", "old")
	waitOld := time.Now().Add(15 * time.Second)
	oldUp := `curl -s -m 2 "http://$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' old):80/" || true`
	for !strings.Contains(sh(t, "docker", "exec", dind, "sh", "-c", oldUp), "old") {
		if time.Now().After(waitOld) {
			t.Fatal("old edge did not come back")
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Log(in("/handover/rollback.sh"))
	in("/handover/rollback.sh") // idempotent
	if strings.Contains(in("iptables-save"), "zyphron-edge-handover") {
		t.Fatal("rollback left handover rules behind")
	}
	time.Sleep(2 * time.Second)
	in("docker", "stop", "-t", "30", "new")
	l.answeredBy(t, "old")
	time.Sleep(5 * time.Second)
	if f := l.failures.Load(); f != 0 {
		t.Fatalf("rollback: %d of %d requests failed: %v", f, l.total.Load(), l.errs)
	}
	t.Logf("%d requests, 0 failed", l.total.Load())
}
