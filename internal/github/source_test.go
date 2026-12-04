package github

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
)

const sha = "3333333333333333333333333333333333333333"

func tarball(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("hello\n")
	_ = tw.WriteHeader(&tar.Header{Name: "acme-shop-333/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "acme-shop-333/app.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
	_, _ = tw.Write(body)
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestSourceFetchesTarballOfCommit(t *testing.T) {
	tb := tarball(t)
	var leaked []string
	codeload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			leaked = append(leaked, a)
		}
		_, _ = w.Write(tb)
	}))
	t.Cleanup(codeload.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/app/installations/7/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"ghs_x","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case r.URL.Path == "/repos/acme/shop/installation" && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "):
			_, _ = w.Write([]byte(`{"id":7}`))
		case r.Header.Get("Authorization") != "token ghs_x":
			w.WriteHeader(http.StatusUnauthorized)
		case (r.URL.Path == "/repos/acme/shop/commits/main" || r.URL.Path == "/repos/acme/shop/commits/"+sha) && r.Header.Get("Accept") == "application/vnd.github.sha":
			_, _ = w.Write([]byte(sha))
		case r.URL.Path == "/repos/acme/shop/tarball/"+sha:
			http.Redirect(w, r, codeload.URL+"/acme/shop/legacy.tar.gz/"+sha, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	src := Source{Apps: Static(&App{ID: 42, Key: testKey, API: api.URL})}
	dir := t.TempDir()
	got, err := src.Fetch(context.Background(), pipeline.Request{Repo: "acme/shop", Ref: "main", Installation: 7}, dir)
	if err != nil || got != sha {
		t.Fatalf("sha %q, %v", got, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "app.txt")); err != nil || string(b) != "hello\n" {
		t.Fatalf("checkout: %q, %v", b, err)
	}
	// A manual run names no installation: the app looks it up.
	if got, err := src.Fetch(context.Background(), pipeline.Request{Repo: "acme/shop", Ref: sha}, t.TempDir()); err != nil || got != sha {
		t.Fatalf("without installation: %q, %v", got, err)
	}
	if len(leaked) != 0 {
		t.Fatalf("the installation token was sent to the download host: %q", leaked)
	}
	for name, req := range map[string]pipeline.Request{
		"not installed": {Repo: "acme/none", Ref: "main"},
		"bad repo":      {Repo: "acme/../x", Ref: "main", Installation: 7},
		"unknown ref":   {Repo: "acme/shop", Ref: "nope", Installation: 7},
	} {
		if _, err := src.Fetch(context.Background(), req, t.TempDir()); err == nil || strings.Contains(err.Error(), "ghs_x") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSourceWithoutApp(t *testing.T) {
	src := Source{Apps: &Settings{}}
	if _, err := src.Fetch(context.Background(), pipeline.Request{Repo: "acme/shop", Ref: "main", Installation: 7}, t.TempDir()); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("fetch without an app: %v", err)
	}
}
