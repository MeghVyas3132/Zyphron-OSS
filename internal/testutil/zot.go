//go:build integration

package testutil

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// StartZot runs a throwaway zot registry (garbage collection every second) on
// network ("" for none) and returns its URL from the host and its container
// name (its host name on network). Removed when the test ends.
func StartZot(t testing.TB, image, network string) (hostURL, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := `{"distSpecVersion":"1.1.0","storage":{"rootDirectory":"/var/lib/registry","gc":true,"gcDelay":"1s","gcInterval":"1s"},` +
		`"http":{"address":"0.0.0.0","port":"5000"},"log":{"level":"warn"}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o644); err != nil { //nolint:gosec // read by zot in the container
		t.Fatal(err)
	}
	port := FreePort(t)
	name = fmt.Sprintf("zy-it-zot-%d", port)
	c := plan.Container{Service: "zot", Name: name, Image: image, Aliases: []string{name},
		Command: []string{"serve", "/etc/zot-test/config.json"},
		Volumes: []plan.Mount{{Source: dir, Target: "/etc/zot-test", ReadOnly: true}},
		Ports:   []plan.Port{{HostIP: "127.0.0.1", Host: port, Container: 5000}}}
	if network != "" {
		c.Networks = []string{network}
	}
	if err := rt.Pull(ctx, c.Image); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, c, map[string]string{"art.zyphron.test": "zot"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	hostURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	for {
		if resp, err := http.Get(hostURL + "/v2/"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return hostURL, name
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("zot never answered")
		case <-time.After(200 * time.Millisecond):
		}
	}
}
