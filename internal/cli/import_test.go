package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func composeFake() *runtime.Fake {
	rt := runtime.NewFake()
	labels := func(svc string) map[string]string {
		return map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": svc}
	}
	rt.AddInspected(runtime.Inspected{Name: "legacy-web-1", Image: "legacy/web", ImageID: "sha256:web", Running: true, Labels: labels("web"),
		Env: []string{"PATH=/bin", "DATABASE_URL=postgres://db/app"}, Exposed: []string{"3000/tcp"}, Networks: []string{"legacy_default"}})
	rt.AddInspected(runtime.Inspected{Name: "legacy-db-1", Image: "postgres:16", ImageID: "sha256:pg", Running: true, Labels: labels("db"),
		Mounts: []string{"legacy_pg:/var/lib/postgresql/data"}, Networks: []string{"legacy_default"}})
	rt.AddInspected(runtime.Inspected{Name: "other-web-1", Image: "x", Running: true,
		Labels: map[string]string{"com.docker.compose.project": "other", "com.docker.compose.service": "web"}})
	rt.SetImageDefaults("sha256:web", runtime.ImageDefaults{Env: []string{"PATH=/bin"}})
	return rt
}

func TestImportComposeDryRunAndApply(t *testing.T) {
	rt := composeFake()
	old := composeDocker
	composeDocker = func() (compose.Source, func(), error) { return rt, func() {}, nil }
	t.Cleanup(func() { composeDocker = old })

	out, err := run(t, "import", "compose", "legacy", "--into", "shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"legacy-web-1", "service shop/web", "port 3000", "adopt legacy-db-1", "postgres", "dry run"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry run lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "other-web-1") {
		t.Fatalf("another project's container listed:\n%s", out)
	}

	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.Path+" "+string(b))
		mu.Unlock()
		if r.URL.Path == "/v1/projects" {
			w.WriteHeader(http.StatusConflict) // the project exists: fine
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "exists"})
			return
		}
		if r.Method == "GET" { // no such service yet
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	if _, err := run(t, "import", "compose", "legacy", "--into", "shop", "--apply", "--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(reqs, "\n")
	for _, want := range []string{
		`POST /v1/projects {"name":"shop"}`,
		`POST /v1/projects/shop/adopted {"name":"legacy-db-1"}`,
		`PUT /v1/projects/shop/services/web {"port":3000,"env":{"DATABASE_URL":"postgres://db/app"},"networks":["legacy_default"],"memory_mb":512}`,
		`POST /v1/projects/shop/services/web/deploy {"image":"sha256:web"}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("requests lack %q:\n%s", want, got)
		}
	}
	// Adopted before the services are created: they may need it on the network.
	if strings.Index(got, "/adopted") > strings.Index(got, "/services/web ") {
		t.Fatalf("order:\n%s", got)
	}
}

func TestImportArchive(t *testing.T) {
	dir := t.TempDir() + "/legacy"
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/docker-compose.yml", []byte("services: {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := runtime.NewFake()
	labels := func(svc string) map[string]string {
		return map[string]string{"com.docker.compose.project": "legacy", "com.docker.compose.service": svc,
			"com.docker.compose.project.working_dir": dir}
	}
	webID := rt.AddInspected(runtime.Inspected{Name: "legacy-web-1", Running: true, Labels: labels("web")})
	rt.AddInspected(runtime.Inspected{Name: "legacy-db-1", Running: true, Labels: labels("db")})
	restore := SetComposeSource(rt)
	t.Cleanup(restore)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"adopted":[{"name":"legacy-db-1","project":"shop"}]}`))
	}))
	t.Cleanup(srv.Close)
	args := []string{"import", "archive", "legacy", "--into", "shop", "--server", srv.URL, "--token", "t"}

	// The web container still runs: its cutover is not done.
	if _, err := run(t, args...); err == nil || !strings.Contains(err.Error(), "legacy-web-1") {
		t.Fatalf("archived with the old web container running: %v", err)
	}
	rt.SetDetail(webID, func(in *runtime.Inspected) { in.Running = false })
	out, err := run(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, dir+".migrated-") {
		t.Fatalf("output %q", out)
	}
	if _, err := os.Stat(dir + "/README"); err != nil {
		t.Fatal(err)
	}
}

// A container still reading files from the directory (a moved service's
// config bind mount) stops the archive: they would vanish under it.
func TestImportArchiveRefusesUsedDirectory(t *testing.T) {
	dir := t.TempDir() + "/legacy"
	if err := os.MkdirAll(dir+"/config", 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/docker-compose.yml", []byte("services: {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := runtime.NewFake()
	rt.AddInspected(runtime.Inspected{Name: "legacy-web-1", Running: false, Labels: map[string]string{
		"com.docker.compose.project": "legacy", "com.docker.compose.service": "web", "com.docker.compose.project.working_dir": dir}})
	rt.AddInspected(runtime.Inspected{Name: "shop-web-r1-0", Running: true, Mounts: []string{dir + "/config:/etc/app:ro"}})
	restore := SetComposeSource(rt)
	t.Cleanup(restore)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"adopted":[]}`))
	}))
	t.Cleanup(srv.Close)
	_, err := run(t, "import", "archive", "legacy", "--into", "shop", "--server", srv.URL, "--token", "t")
	if err == nil || !strings.Contains(err.Error(), "shop-web-r1-0") {
		t.Fatalf("archived a directory a container mounts: %v", err)
	}
	if _, err := os.Stat(dir + "/docker-compose.yml"); err != nil {
		t.Fatal("the directory was moved")
	}
}

// A slip in the project's name must not archive a directory that is in use,
// and neither must a slash after it.
func TestImportArchiveOfAWrongName(t *testing.T) {
	dir := t.TempDir() + "/legacy"
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/docker-compose.yml", []byte("services: {}"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := runtime.NewFake()
	rt.AddInspected(runtime.Inspected{Name: "legacy-web-1", Running: true, Labels: map[string]string{
		"com.docker.compose.project": "legacy", "com.docker.compose.service": "web", "com.docker.compose.project.working_dir": dir}})
	t.Cleanup(SetComposeSource(rt))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"adopted":[]}`)) }))
	t.Cleanup(srv.Close)
	for _, name := range []string{"legasy", "legacy"} {
		_, err := run(t, "import", "archive", name, "--into", "shop", "--dir", dir+"/", "--server", srv.URL, "--token", "t")
		if err == nil || !strings.Contains(err.Error(), "legacy-web-1") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	rt2 := runtime.NewFake()
	rt2.AddInspected(runtime.Inspected{Name: "app", Running: true, Mounts: []string{dir + ":/app"}})
	t.Cleanup(SetComposeSource(rt2))
	if _, err := run(t, "import", "archive", "legacy", "--into", "shop", "--dir", dir+"/", "--server", srv.URL, "--token", "t"); err == nil || !strings.Contains(err.Error(), "mounted by app") {
		t.Fatal(err)
	}
}
