package proxy

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

var update = flag.Bool("update", false, "rewrite golden files")

func dockerDNS(service string, port int) string { return service + ":" + itoa(port) }

func basicRoutes() []plan.Route {
	return []plan.Route{{
		Hosts: []string{"app.zyphron.art"},
		Upstreams: []plan.Upstream{
			{Service: "web-blue", Port: 3000, Weight: 90},
			{Service: "web-green", Port: 3000, Weight: 10},
		},
		HealthPath: "/healthz",
	}}
}

func TestBuildConfigGolden(t *testing.T) {
	cfg, err := BuildConfig(basicRoutes(), dockerDNS, Options{AdminListen: "localhost:2019", HTTPPort: 80, AccessLog: true})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	var pretty map[string]any
	if err := json.Unmarshal(cfg, &pretty); err != nil {
		t.Fatalf("config is not JSON: %v", err)
	}
	golden := "testdata/basic.golden.json"
	if *update {
		if err := os.WriteFile(golden, cfg, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if string(want) != string(cfg) {
		t.Fatalf("config differs from %s:\n%s", golden, cfg)
	}
}

func TestBuildConfigWeightsFollowUpstreamOrder(t *testing.T) {
	cfg, _ := BuildConfig(basicRoutes(), dockerDNS, Options{HTTPPort: 80})
	s := string(cfg)
	if !strings.Contains(s, `"weighted_round_robin"`) || !strings.Contains(s, `"weights":[90,10]`) {
		t.Fatalf("weights missing or reordered: %s", s)
	}
	if strings.Index(s, "web-blue:3000") > strings.Index(s, "web-green:3000") {
		t.Fatal("upstreams not in plan order")
	}
}

func TestBuildConfigRejectsZeroUpstreams(t *testing.T) {
	r := basicRoutes()
	r[0].Upstreams = nil
	if _, err := BuildConfig(r, dockerDNS, Options{HTTPPort: 80}); err == nil {
		t.Fatal("route without upstreams accepted")
	}
}

func TestClientKeepsRunningConfigOnReject(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/load" {
			posts.Add(1)
			b, _ := io.ReadAll(r.Body)
			if len(b) == 0 {
				t.Error("empty body sent to /load")
			}
			http.Error(w, `{"error":"loading config: bad weights"}`, http.StatusBadRequest)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	c := Client{Admin: srv.URL}
	err := ApplyWithRetry(context.Background(), c, []byte(`{"apps":{}}`), 3)
	if err == nil || !strings.Contains(err.Error(), "bad weights") {
		t.Fatalf("want Caddy's error, got %v", err)
	}
	if posts.Load() != 3 {
		t.Fatalf("want 3 attempts, got %d", posts.Load())
	}
	if err := ApplyWithRetry(context.Background(), c, nil, 3); err == nil {
		t.Fatal("empty config was accepted")
	}
	if posts.Load() != 3 {
		t.Fatal("empty config was sent to Caddy")
	}
}

func TestClientLoadSuccess(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Content-Type") + " " + string(b)
	}))
	defer srv.Close()
	if err := (Client{Admin: srv.URL}).Load(context.Background(), []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if got != `POST /load application/json {"x":1}` {
		t.Fatalf("request was %q", got)
	}
}

func TestClientOverUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "admin.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(b)
	})}
	go func() { _ = srv.Serve(l) }()
	defer func() { _ = srv.Close() }()
	if err := (Client{Admin: "unix://" + sock}).Load(context.Background(), []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if got != `POST /load {"x":1}` {
		t.Fatalf("request was %q", got)
	}
}

// I10: without a health_path, an active check on "/" would mark apps whose root
// redirects or 404s as down (503 for the whole host). Passive checks only.
func TestNoActiveCheckWithoutHealthPath(t *testing.T) {
	routes := []plan.Route{{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "web", Port: 80, Weight: 1}}}}
	b, err := BuildConfig(routes, func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) }, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"active"`) {
		t.Fatalf("active health check without a health_path:\n%s", b)
	}
	if !strings.Contains(string(b), `"passive"`) {
		t.Fatal("passive health check missing")
	}
	// Requests retry for a few seconds instead of failing while an upstream restarts.
	if !strings.Contains(string(b), `"try_duration":"5s"`) {
		t.Fatalf("no retry window:\n%s", b)
	}
}

func TestAccessLogFileWriter(t *testing.T) {
	routes := []plan.Route{{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "web", Port: 80, Weight: 1}}}}
	b, err := BuildConfig(routes, func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
		Options{AccessLog: true, AccessLogFile: "/var/log/zyphron/access.log"})
	if err != nil {
		t.Fatal(err)
	}
	want := `"writer":{"filename":"/var/log/zyphron/access.log","mode":"0644","output":"file","roll_keep":3,"roll_size_mb":20}`
	if !strings.Contains(string(b), want) {
		t.Fatalf("no file writer %s in:\n%s", want, b)
	}
}

func TestProbeServerOnlyWhenListening(t *testing.T) {
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen []string          `json:"listen"`
					Routes []json.RawMessage `json:"routes"`
					Logs   json.RawMessage   `json:"logs"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	b, err := BuildConfig(nil, nil, Options{ProbeListen: "unix//run/zyphron/caddy/probe.sock", AccessLog: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	ps, ok := cfg.Apps.HTTP.Servers["zyphron_probe"]
	if !ok || len(ps.Listen) != 1 || ps.Listen[0] != "unix//run/zyphron/caddy/probe.sock" || len(ps.Routes) != 1 {
		t.Fatalf("probe server = %+v", ps)
	}
	if ps.Logs != nil || !strings.Contains(string(ps.Routes[0]), "{http.request.header.X-Zyphron-Upstream}") {
		t.Fatalf("probe route logs to the access log or dials a fixed upstream: %s", ps.Routes[0])
	}
	b, _ = BuildConfig(nil, nil, Options{})
	if strings.Contains(string(b), "zyphron_probe") {
		t.Fatal("probe server without ProbeListen")
	}
}

// A host Zyphron does not serve gets 404, not Caddy's empty 200 (which looks
// like a live site to a probe or a person).
func TestUnknownHostGets404(t *testing.T) {
	cfg, err := BuildConfig(basicRoutes(), dockerDNS, Options{HTTPPort: 80})
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Match  []any            `json:"match"`
						Handle []map[string]any `json:"handle"`
					} `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		t.Fatal(err)
	}
	routes := c.Apps.HTTP.Servers["zyphron"].Routes
	last := routes[len(routes)-1]
	if len(last.Match) != 0 || len(last.Handle) != 1 || last.Handle[0]["handler"] != "static_response" ||
		last.Handle[0]["status_code"] != float64(404) {
		t.Fatalf("last route %+v, want a catch-all 404", last)
	}
	// Also with no routes at all (a fresh install).
	cfg, _ = BuildConfig(nil, dockerDNS, Options{HTTPPort: 80})
	if !strings.Contains(string(cfg), `"status_code":404`) {
		t.Fatalf("empty config has no 404: %s", cfg)
	}
}
