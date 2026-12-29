//go:build integration

package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/registry"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// BuildKitImage is the rootless BuildKit daemon of deploy/system.yaml.
const BuildKitImage = "moby/buildkit:v0.35.1-rootless"

// startBuildKit runs rootless buildkitd on network (testutil.StartBuildKit).
func startBuildKit(t *testing.T, network string) Builder {
	t.Helper()
	return Builder{Addr: testutil.StartBuildKit(t, BuildKitImage, network)}
}

func network(t *testing.T) string {
	t.Helper()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("zy-it-build-%d", time.Now().UnixNano())
	if err := rt.EnsureNetwork(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), name) })
	return name
}

func TestBuildPushesToZot(t *testing.T) {
	net := network(t)
	zotURL, zotName := testutil.StartZot(t, registry.ZotImage, net)
	b := startBuildKit(t, net)
	// The end-to-end test app, from source, with the Dockerfile Detect writes.
	src := t.TempDir()
	main, err := os.ReadFile("../../test/e2e/testdata/flaky/main.go")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"main.go": main, "go.mod": []byte("module flaky\n\ngo 1.25\n")} {
		if err := os.WriteFile(filepath.Join(src, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec, err := Detect(src, "web")
	if err != nil || spec.Kind != KindGenerated {
		t.Fatalf("detect: %+v, %v", spec, err)
	}
	if err := b.CheckArch(context.Background(), spec); err != nil {
		t.Fatalf("check arch: %v", err)
	}
	df := spec.Dockerfile
	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	digest, err := b.Build(ctx, spec, src, zotName+":5000/demo/web:t1", &logs)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, logs.String())
	}
	if !strings.HasPrefix(digest, "sha256:") || !strings.Contains(logs.String(), "=> ") {
		t.Fatalf("digest %q, logs:\n%s", digest, logs.String())
	}
	reg := registry.Client{Base: zotURL}
	tags, err := reg.Tags(ctx, "demo/web")
	if err != nil || !slices.Contains(tags, "t1") {
		t.Fatalf("tags = %v, %v", tags, err)
	}
	if got, err := reg.Digest(ctx, "demo/web", "t1"); err != nil || got != digest {
		t.Fatalf("pushed digest %q, %v; build said %q", got, err, digest)
	}
	// A context outside the checkout is refused before anything is sent.
	if _, err := b.Build(ctx, Spec{Kind: KindDockerfile, Dockerfile: df, Context: "../.."}, src, zotName+":5000/x:y", nil); err == nil {
		t.Fatal("build context outside the repository accepted")
	}
}

func TestBuildCancelStopsSolve(t *testing.T) {
	net := network(t)
	_, zotName := testutil.StartZot(t, registry.ZotImage, net)
	b := startBuildKit(t, net)
	src := t.TempDir()
	spec := Spec{Kind: KindDockerfile, Context: ".",
		Dockerfile: []byte("FROM alpine:3.22\nRUN echo started && sleep 300\n")}
	var logs syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for !strings.Contains(logs.String(), "started") {
			time.Sleep(100 * time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	_, err := b.Build(ctx, spec, src, zotName+":5000/demo/slow:t1", &logs)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v\n%s", err, logs.String())
	}
	if d := time.Since(start); d > 2*time.Minute {
		t.Fatalf("cancel took %s", d)
	}
	// The daemon is free again: a quick build goes through.
	quick := Spec{Kind: KindDockerfile, Context: ".", Dockerfile: []byte("FROM alpine:3.22\nRUN echo ok\n")}
	qctx, qcancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer qcancel()
	if _, err := b.Build(qctx, quick, src, zotName+":5000/demo/quick:t1", nil); err != nil {
		t.Fatalf("build after cancel: %v", err)
	}
}

// syncBuffer is a bytes.Buffer safe for one writer and one reader.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
