//go:build integration

package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// startZot runs zot with the same storage settings as deploy/system.yaml.
func startZot(t *testing.T) string {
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
	port := testutil.FreePort(t)
	c := plan.Container{Service: "zot", Name: fmt.Sprintf("zy-it-zot-%d", port), Image: ZotImage,
		Command: []string{"serve", "/etc/zot-test/config.json"},
		Volumes: []plan.Mount{{Source: dir, Target: "/etc/zot-test", ReadOnly: true}},
		Ports:   []plan.Port{{HostIP: "127.0.0.1", Host: port, Container: 5000}}}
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
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	for {
		if resp, err := http.Get(base + "/v2/"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				return base
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("zot never answered")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func digestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

// push uploads a one-layer image whose content is unique to tag.
func push(t *testing.T, base, repo, tag string) {
	t.Helper()
	blob := func(b []byte) string {
		resp, err := http.Post(base+"/v2/"+repo+"/blobs/uploads/", "", nil)
		if err != nil || resp.StatusCode != http.StatusAccepted {
			t.Fatalf("start upload: %v %v", err, resp)
		}
		_ = resp.Body.Close()
		loc := resp.Header.Get("Location")
		if loc[0] == '/' {
			loc = base + loc
		}
		sep := "?"
		if bytes.ContainsRune([]byte(loc), '?') {
			sep = "&"
		}
		req, _ := http.NewRequest(http.MethodPut, loc+sep+"digest="+digestOf(b), bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/octet-stream")
		r, err := http.DefaultClient.Do(req)
		if err != nil || r.StatusCode != http.StatusCreated {
			t.Fatalf("upload blob: %v %v", err, r)
		}
		_ = r.Body.Close()
		return digestOf(b)
	}
	layer := []byte("layer of " + tag)
	config := []byte(`{"architecture":"arm64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}` + "\n" + tag)
	m, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": blob(config), "size": len(config)},
		"layers": []any{map[string]any{"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": blob(layer), "size": len(layer)}},
	})
	req, _ := http.NewRequest(http.MethodPut, base+"/v2/"+repo+"/manifests/"+tag, bytes.NewReader(m))
	req.Header.Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
	r, err := http.DefaultClient.Do(req)
	if err != nil || r.StatusCode != http.StatusCreated {
		t.Fatalf("put manifest: %v %v", err, r)
	}
	_ = r.Body.Close()
}

func TestZotPushDeleteGC(t *testing.T) {
	base := startZot(t)
	ctx := context.Background()
	for _, tag := range []string{"a", "b", "c"} {
		push(t, base, "demo/web", tag)
	}
	c := Client{Base: base}
	if err := Retain(ctx, c, "demo/web", map[string]bool{"c": true}); err != nil {
		t.Fatal(err)
	}
	tags, err := c.Tags(ctx, "demo/web")
	if err != nil || !slices.Equal(tags, []string{"c"}) {
		t.Fatalf("tags after retention = %v, %v", tags, err)
	}
	// The deleted image's layer is garbage-collected; the kept one stays.
	gone := digestOf([]byte("layer of a"))
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Head(base + "/v2/demo/web/blobs/" + gone)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("zot never collected the deleted image's layer")
		}
		time.Sleep(time.Second)
	}
	if resp, err := http.Head(base + "/v2/demo/web/blobs/" + digestOf([]byte("layer of c"))); err != nil || resp.StatusCode != 200 {
		t.Fatalf("kept layer gone: %v %v", err, resp)
	}
}
