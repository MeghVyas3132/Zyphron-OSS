package cli

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

func TestGitHubSetupCommand(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusOK, `{"manifest":{},"setup_url":"https://zy.example.com/api/github/setup?state=abc"}`)
	out, err := run(t, "github", "setup", "--server", srv.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	if rc.reqs[0] != "GET /v1/github/manifest Bearer t " || !strings.Contains(out, "https://zy.example.com/api/github/setup?state=abc") {
		t.Fatalf("requests %q, output %q", rc.reqs, out)
	}
	out, _ = run(t, "github", "setup", "--org", "acme", "--server", srv.URL, "--token", "t")
	if !strings.Contains(out, "https://zy.example.com/api/github/setup?state=abc&org=acme") {
		t.Fatalf("org output %q", out)
	}
}

func TestServicesLinkCommand(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusNoContent, ``)
	if _, err := run(t, "services", "link", "shop/web", "--repo", "acme/shop", "--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "services", "link", "shop/web", "--repo", "acme/shop", "--branch", "release", "--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, "services", "unlink", "shop/web", "--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`PUT /v1/projects/shop/services/web/repo Bearer t {"branch":"main","repo":"acme/shop"}`,
		`PUT /v1/projects/shop/services/web/repo Bearer t {"branch":"release","repo":"acme/shop"}`,
		`PUT /v1/projects/shop/services/web/repo Bearer t {"branch":"","repo":""}`,
	}
	if strings.Join(rc.reqs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests\n%s", strings.Join(rc.reqs, "\n"))
	}
	if _, err := run(t, "services", "link", "shop/web", "--server", srv.URL, "--token", "t"); err == nil {
		t.Fatal("link without --repo accepted")
	}
}

// A linked service runs without --ref: the server builds its deploy branch.
func TestRunLinkedServiceWithoutRef(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusCreated, `{"id":"p1"}`)
	if _, err := run(t, "run", "shop/web", "--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if rc.reqs[0] != `POST /v1/projects/shop/services/web/runs Bearer t {}` {
		t.Fatalf("requests %q", rc.reqs)
	}
}

func TestGitHubSettingsNeedHTTPSAndKey(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	if gh, err := gitHubSettings("", "/nonexistent", nil, log); gh != nil || err != nil {
		t.Fatalf("no public URL: %v, %v", gh, err)
	}
	for _, u := range []string{"http://zy.example.com", "https://", "https://zy.example.com/sub", "zy.example.com"} {
		if _, err := gitHubSettings(u, "/nonexistent", nil, log); err == nil || !strings.Contains(err.Error(), "--public-url") {
			t.Fatalf("%s: %v", u, err)
		}
	}
	if _, err := gitHubSettings("https://zy.example.com", "/nonexistent/master.key", nil, log); err == nil || !strings.Contains(err.Error(), "master key") {
		t.Fatalf("missing key: %v", err)
	}
	key := filepath.Join(t.TempDir(), "master.key")
	if _, err := ensureMasterKey(key); err != nil {
		t.Fatal(err)
	}
	if gh, err := gitHubSettings("https://zy.example.com/", key, nil, log); err != nil || gh == nil {
		t.Fatalf("valid settings: %v, %v", gh, err)
	}
}

type countNotifier struct{ n int }

func (c *countNotifier) Notify(evs []release.Event) { c.n += len(evs) }

func TestNotifiersFanOut(t *testing.T) {
	var noMail *notify.Notifier // no mail settings
	a, b := &countNotifier{}, &countNotifier{}
	notifiers{noMail, a, b}.Notify([]release.Event{{Kind: release.KindPromoted}})
	if a.n != 1 || b.n != 1 {
		t.Fatalf("listeners got %d and %d events", a.n, b.n)
	}
}

// A removed preview's images are deleted from the registry.
func TestFreePreviewImages(t *testing.T) {
	var mu sync.Mutex
	var deleted []string
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/v2/shop/pr7-web/tags/list":
			_, _ = w.Write([]byte(`{"name":"shop/pr7-web","tags":["p1","p2"]}`))
		case r.Method == "HEAD" && strings.HasPrefix(r.URL.Path, "/v2/shop/pr7-web/manifests/"):
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.TrimPrefix(r.URL.Path, "/v2/shop/pr7-web/manifests/"))
		case r.Method == "DELETE":
			deleted = append(deleted, r.URL.Path)
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer reg.Close()
	freePreviewImages(reg.URL, slog.New(slog.DiscardHandler))(context.Background(), "shop", "pr7-web")
	slices.Sort(deleted)
	if want := []string{"/v2/shop/pr7-web/manifests/sha256:p1", "/v2/shop/pr7-web/manifests/sha256:p2"}; !slices.Equal(deleted, want) {
		t.Fatalf("deleted %v", deleted)
	}
	if freePreviewImages("", nil) != nil {
		t.Fatal("no registry: there is nothing to free")
	}
}

// Preview releases go to the feed and GitHub, not to email.
func TestPreviewEventsNotMailed(t *testing.T) {
	c := &countNotifier{}
	noPreviews{c}.Notify([]release.Event{
		{Service: "shop-web", Kind: release.KindPromoted},
		{Service: "shop-pr12-web", Kind: release.KindRolledBack},
	})
	if c.n != 1 {
		t.Fatalf("mailed %d events", c.n)
	}
}
