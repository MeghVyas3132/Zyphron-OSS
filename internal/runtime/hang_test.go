package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A Docker that accepts a request and never answers must not hold the agent.
func TestCallsToAHungDockerEnd(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	t.Setenv("DOCKER_HOST", strings.Replace(srv.URL, "http", "tcp", 1))
	d, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	d.callTimeout = 50 * time.Millisecond
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"list":    func() error { _, err := d.List(ctx); return err },
		"healthy": func() error { _, err := d.Healthy(ctx, "x"); return err },
		"inspect": func() error { _, err := d.Inspect(ctx, "x"); return err },
		"image":   func() error { _, err := d.HasImage(ctx, "x"); return err },
		"network": func() error { return d.EnsureNetwork(ctx, "x") },
		"start":   func() error { return d.Start(ctx, "x") },
		"stop":    func() error { return d.Stop(ctx, "x", 0) },
		"restart": func() error { return d.Restart(ctx, "x", 0) },
		"remove":  func() error { return d.Remove(ctx, "x") },
	} {
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: no error from a Docker that never answered", name)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: still waiting", name)
		}
	}
}
