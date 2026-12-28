package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// recorder answers every request with code/body and records "METHOD PATH BODY".
type recorder struct {
	mu   sync.Mutex
	reqs []string
}

func (rc *recorder) server(t *testing.T, code int, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.reqs = append(rc.reqs, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Authorization")+" "+strings.TrimSpace(string(b)))
		rc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := NewRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(io.Discard)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func TestDeployCommand(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusCreated, `{"release":"rabc123def","revision":7}`)
	out, err := run(t, "deploy", "demo/web", "--image", "ghcr.io/me/web:2", "--strategy", "canary",
		"--server", srv.URL, "--token", "zy_owner_x")
	if err != nil {
		t.Fatal(err)
	}
	want := `POST /v1/projects/demo/services/web/deploy Bearer zy_owner_x {"image":"ghcr.io/me/web:2","strategy":"canary"}`
	if len(rc.reqs) != 1 || rc.reqs[0] != want {
		t.Fatalf("requests = %q", rc.reqs)
	}
	if !strings.Contains(out, "rabc123def") {
		t.Fatalf("output = %q", out)
	}
	if _, err := run(t, "deploy", "web", "--image", "x", "--server", srv.URL, "--token", "t"); err == nil {
		t.Fatal("target without project accepted")
	}
}

func TestDeployCommandShowsReleaseInProgress(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusConflict, `{"error":"release r1 is in progress; wait for it, abort it, or deploy with replace","release":"r1"}`)
	_, err := run(t, "deploy", "demo/web", "--image", "web:2", "--server", srv.URL, "--token", "t")
	if err == nil || !strings.Contains(err.Error(), "r1 is in progress") {
		t.Fatalf("want the server's reason, got %v", err)
	}
	_, _ = run(t, "deploy", "demo/web", "--image", "web:2", "--replace", "--server", srv.URL, "--token", "t")
	if !strings.Contains(rc.reqs[1], `"replace":true`) {
		t.Fatalf("replace not sent: %q", rc.reqs[1])
	}
}

func TestManualControlCommands(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusOK, `{"release":"r2","action_revision":4,"revision":9}`)
	for _, a := range []string{"promote", "pause", "resume", "abort"} {
		if _, err := run(t, a, "demo/web", "--server", srv.URL, "--token", "t"); err != nil {
			t.Fatalf("%s: %v", a, err)
		}
	}
	rb := rc.server(t, http.StatusCreated, `{"release":"r9","revision":10}`)
	if _, err := run(t, "rollback", "demo/web", "r1", "--server", rb.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST /v1/projects/demo/services/web/promote Bearer t",
		"POST /v1/projects/demo/services/web/pause Bearer t",
		"POST /v1/projects/demo/services/web/resume Bearer t",
		"POST /v1/projects/demo/services/web/abort Bearer t",
		`POST /v1/projects/demo/services/web/rollback Bearer t {"release":"r1"}`,
	}
	for i, w := range want {
		if strings.TrimSpace(rc.reqs[i]) != w {
			t.Fatalf("request %d = %q, want %q", i, rc.reqs[i], w)
		}
	}
}

func TestReleasesAndEventsCommands(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusOK, `[{"id":"r2","image":"web:2","status":"rolled_back","created_at":"2026-12-04T10:00:00Z",
		"summary":{"message":"candidate 5xx 4.0% > limit 1.0%"}},{"id":"r1","image":"web:1","status":"promoted","created_at":"2026-12-04T09:00:00Z"}]`)
	out, err := run(t, "releases", "demo/web", "--server", srv.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"r2", "rolled_back", "candidate 5xx 4.0%", "r1", "promoted"} {
		if !strings.Contains(out, s) {
			t.Fatalf("releases output lacks %q:\n%s", s, out)
		}
	}
	var ev recorder
	es := ev.server(t, http.StatusOK, `[{"seq":3,"id":"e","service":"demo-web","release":"r2","kind":"release.rolled_back","message":"5xx high","at":"2026-12-04T10:00:00Z"}]`)
	out, err = run(t, "events", "--after", "2", "--server", es.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "demo-web") || !strings.Contains(out, "release.rolled_back") || !strings.Contains(out, "5xx high") ||
		!strings.HasPrefix(ev.reqs[0], "GET /v1/events?after=2 ") {
		t.Fatalf("events: %q / %q", out, ev.reqs)
	}
}

func TestServiceAndProjectCommands(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusCreated, `{}`)
	if _, err := run(t, "projects", "create", "demo", "--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	ok := rc.server(t, http.StatusOK, `{"revision":3}`)
	if _, err := run(t, "services", "set", "demo/web", "--port", "8080", "--replicas", "2", "--memory", "512", "--max-memory", "2048",
		"--health-path", "/healthz", "--env", "A=1", "--release-command", "bin/migrate up",
		"--server", ok.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if rc.reqs[0] != `POST /v1/projects Bearer t {"name":"demo"}` {
		t.Fatalf("project request %q", rc.reqs[0])
	}
	for _, s := range []string{`PUT /v1/projects/demo/services/web `, `"port":8080`, `"replicas":2`, `"memory_mb":512`, `"max_memory_mb":2048`,
		`"health_path":"/healthz"`, `"env":{"A":"1"}`, `"release_command":["bin/migrate","up"]`} {
		if !strings.Contains(rc.reqs[1], s) {
			t.Fatalf("service request lacks %s: %q", s, rc.reqs[1])
		}
	}
}

func TestServicesSetSendsOnlyGivenFlags(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusOK, `{"revision":3}`)
	if _, err := run(t, "services", "set", "demo/web", "--replicas", "2", "--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if want := `PUT /v1/projects/demo/services/web Bearer t {"replicas":2}`; len(rc.reqs) != 1 || rc.reqs[0] != want {
		t.Fatalf("requests = %q (a flag not given would reset that setting)", rc.reqs)
	}
}

func TestServicesSetVolumesNetworksCommandCron(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusOK, `{"revision":3}`)
	if _, err := run(t, "services", "set", "mon/grafana", "--volume", "mon_grafana:/var/lib/grafana", "--volume", "/srv/prov:/etc/prov:ro",
		"--network", "mon_default", "--command", "grafana server", "--cron", "backup|0 3 * * *|grafana backup|Asia/Kolkata",
		"--server", srv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	want := `PUT /v1/projects/mon/services/grafana Bearer t {"command":["grafana","server"],` +
		`"cron":[{"name":"backup","schedule":"0 3 * * *","command":["grafana","backup"],"timezone":"Asia/Kolkata"}],` +
		`"networks":["mon_default"],"volumes":[{"source":"mon_grafana","target":"/var/lib/grafana"},` +
		`{"source":"/srv/prov","target":"/etc/prov","read_only":true}]}`
	if len(rc.reqs) != 1 || rc.reqs[0] != want {
		t.Fatalf("requests = %q", rc.reqs)
	}
	var cl recorder
	csrv := cl.server(t, http.StatusOK, `{"revision":4}`)
	if _, err := run(t, "services", "set", "mon/grafana", "--clear", "cron,volumes", "--server", csrv.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if want := `PUT /v1/projects/mon/services/grafana Bearer t {"cron":[],"volumes":[]}`; cl.reqs[0] != want {
		t.Fatalf("clear: %q", cl.reqs)
	}
	for _, bad := range [][]string{{"--volume", "nocolon"}, {"--cron", "only|two"}, {"--clear", "env"}} {
		if _, err := run(t, append([]string{"services", "set", "mon/grafana", "--server", csrv.URL, "--token", "t"}, bad...)...); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestDomainsCommands(t *testing.T) {
	var rc recorder
	added := rc.server(t, http.StatusCreated, `{"host":"shop.example.com","status":"pending","why":"waiting for DNS",`+
		`"record":{"type":"CNAME","name":"shop.example.com","value":"shop.zyphron.example"}}`)
	out, err := run(t, "domains", "add", "shop/web", "Shop.Example.com", "--server", added.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	if rc.reqs[0] != `POST /v1/projects/shop/domains Bearer t {"host":"Shop.Example.com","service":"web"}` ||
		!strings.Contains(out, "CNAME") || !strings.Contains(out, "shop.zyphron.example") || !strings.Contains(out, "pending") {
		t.Fatalf("request %q, output:\n%s", rc.reqs[0], out)
	}
	if _, err := run(t, "domains", "add", "shop", "a.example.com", "--server", added.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if rc.reqs[1] != `POST /v1/projects/shop/domains Bearer t {"host":"a.example.com"}` {
		t.Fatalf("project-level add %q", rc.reqs[1])
	}
	listed := rc.server(t, http.StatusOK, `[{"host":"shop.example.com","project":"shop","service":"web","status":"verified",`+
		`"why":"CNAME to shop.zyphron.example","record":{"type":"CNAME","name":"shop.example.com","value":"shop.zyphron.example"}}]`)
	out, err = run(t, "domains", "list", "shop", "--server", listed.URL, "--token", "t")
	if err != nil || !strings.Contains(out, "shop.example.com") || !strings.Contains(out, "verified") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	gone := rc.server(t, http.StatusNoContent, ``)
	if _, err := run(t, "domains", "remove", "shop", "shop.example.com", "--server", gone.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if last := rc.reqs[len(rc.reqs)-1]; last != `DELETE /v1/projects/shop/domains/shop.example.com Bearer t ` {
		t.Fatalf("remove %q", last)
	}
}

func TestProjectsCloudflare(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusOK, `{"proxied":true,"changed":["shop.example.com"],`+
		`"skipped":[{"name":"shop.zyphron.example","why":"no Cloudflare DNS record: covered by a wildcard"}]}`)
	out, err := run(t, "projects", "cloudflare", "shop", "on", "--server", srv.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	if rc.reqs[0] != `PUT /v1/projects/shop/cloudflare Bearer t {"proxied":true}` ||
		!strings.Contains(out, "shop.example.com") || !strings.Contains(out, "wildcard") {
		t.Fatalf("request %q, output %q", rc.reqs[0], out)
	}
	if _, err := run(t, "projects", "cloudflare", "shop", "maybe", "--server", srv.URL, "--token", "t"); err == nil {
		t.Fatal("on|off not enforced")
	}
}

func TestServicesSetHTTPRules(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusOK, `{"revision":3}`)
	set := func(args ...string) error {
		_, err := run(t, append([]string{"services", "set", "shop/web", "--server", srv.URL, "--token", "t"}, args...)...)
		return err
	}
	if err := set("--request-header", "X-Real-IP: {client_ip}", "--request-header", "-Cf-Connecting-Ip",
		"--response-header", "X-Frame-Options: DENY", "--redirect", "/old/* /new/* 301"); err != nil {
		t.Fatal(err)
	}
	if want := `PUT /v1/projects/shop/services/web Bearer t {"http":{"request_headers":{"Cf-Connecting-Ip":"","X-Real-IP":"{client_ip}"},` +
		`"response_headers":{"X-Frame-Options":"DENY"},"redirects":[{"from":"/old/*","to":"/new/*","status":301}]}}`; rc.reqs[0] != want {
		t.Fatalf("request %q", rc.reqs[0])
	}
	if err := set("--clear", "http"); err != nil || rc.reqs[1] != `PUT /v1/projects/shop/services/web Bearer t {"http":null}` {
		t.Fatalf("clear: %v %q", err, rc.reqs)
	}
	for _, bad := range [][]string{{"--request-header", "NoValue"}, {"--response-header", "X-Empty:"}, {"--redirect", "/only"},
		{"--redirect", "/a /b x"}, {"--redirect", "/a /b 200"}, {"--clear", "http", "--redirect", "/a /b"}} {
		if err := set(bad...); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if len(rc.reqs) != 2 {
		t.Errorf("a refused rule was sent: %q", rc.reqs[2:])
	}
}
