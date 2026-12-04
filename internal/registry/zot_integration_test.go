//go:build integration

package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

func startZot(t *testing.T) string {
	base, _ := testutil.StartZot(t, ZotImage, "")
	return base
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
