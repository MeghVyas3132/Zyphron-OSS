package build

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeHub serves manifests: an index per multi-arch image, a single manifest
// with a config blob for single-arch ones.
func fakeHub(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	index := func(archs ...string) []byte {
		var ms []any
		for _, a := range archs {
			ms = append(ms, map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:" + a,
				"platform": map[string]string{"os": "linux", "architecture": a}})
		}
		b, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": ms})
		return b
	}
	hits := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/v2/multi/manifests/1.0":
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			_, _ = w.Write(index("amd64", "arm64"))
		case "/v2/onlyamd/manifests/1.0":
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			_, _ = w.Write(index("amd64"))
		case "/v2/single/manifests/1.0":
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = w.Write([]byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"sha256:cfg"}}`))
		case "/v2/single/blobs/sha256:cfg":
			_, _ = w.Write([]byte(`{"architecture":"amd64","os":"linux"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), hits
}

// A Dockerfile's FROM host is chosen by whoever pushes: by default the check
// never connects to a loopback, private or link-local address (the cloud
// metadata service, the database), and leaves such images to BuildKit.
func TestCheckArchStaysOffPrivateAddresses(t *testing.T) {
	hub, hits := fakeHub(t)
	b := Builder{Arch: "arm64"}
	spec := Spec{Kind: KindDockerfile, Dockerfile: []byte("FROM " + hub + "/onlyamd:1.0\nFROM 169.254.169.254/latest:1\n")}
	if err := b.CheckArch(context.Background(), spec); err != nil {
		t.Fatalf("private bases should be skipped, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the check reached a loopback registry %d times", hits.Load())
	}
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1",
		"0.0.0.0", "::1", "fe80::1", "fc00::1", "::ffff:127.0.0.1", "224.0.0.1"} {
		if publicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s counted as public", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !publicAddr(netip.MustParseAddr(a)) {
			t.Errorf("%s not counted as public", a)
		}
	}
}

func TestCheckArchRefusesMissingVariant(t *testing.T) {
	hub, _ := fakeHub(t)
	b := Builder{Arch: "arm64", HTTP: &http.Client{}} // an explicit client may reach the loopback hub
	ok := Spec{Kind: KindDockerfile, Dockerfile: []byte("# syntax=docker/dockerfile:1\nARG X=1\nFROM --platform=$BUILDPLATFORM " + hub +
		"/multi:1.0 AS build\nRUN true\nFROM build AS again\nFROM scratch\nCOPY --from=again / /\n")}
	if err := b.CheckArch(context.Background(), ok); err != nil {
		t.Fatalf("multi-arch bases refused: %v", err)
	}
	for _, img := range []string{"onlyamd:1.0", "single:1.0"} {
		bad := Spec{Kind: KindDockerfile, Dockerfile: []byte("FROM " + hub + "/multi:1.0\nFROM " + hub + "/" + img + "\n")}
		err := b.CheckArch(context.Background(), bad)
		if want := "base image " + hub + "/" + img + " has no linux/arm64 variant"; err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v, want %q", img, err, want)
		}
	}
	missing := Spec{Kind: KindDockerfile, Dockerfile: []byte("FROM " + hub + "/nope:1.0\n")}
	if err := b.CheckArch(context.Background(), missing); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("missing image: %v", err)
	}
}

// The build context never leaves the checkout, also not through a symlink.
func TestBuildContextWithinCheckout(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "app"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "etc")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("app", filepath.Join(dir, "inside")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"..", "../x", "/etc", "etc", "etc/sub", "app/../.."} {
		if got, err := within(dir, bad); err == nil {
			t.Errorf("within(%q) = %q, want an error", bad, got)
		}
	}
	for _, good := range []string{"", ".", "app", "inside", "app/../app"} {
		if _, err := within(dir, good); err != nil {
			t.Errorf("within(%q): %v", good, err)
		}
	}
}
