//go:build integration

package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/metrics"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func run(t *testing.T, ctx context.Context, rt *runtime.Docker, c plan.Container) {
	t.Helper()
	if have, _ := rt.HasImage(ctx, c.Image); have {
		// built here, or pulled before
	} else if err := rt.Pull(ctx, c.Image); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, c, map[string]string{"zyphron.test": "proxy"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
}

// share sends n requests and returns the fraction answered by name.
func share(t *testing.T, url, host, name string, n int) float64 {
	t.Helper()
	hits := 0
	for i := 0; i < n; i++ {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d: %s", i, resp.StatusCode, b)
		}
		if strings.Contains(string(b), "Name: "+name) {
			hits++
		}
	}
	return float64(hits) / float64(n)
}

// waitServing waits for host to answer 200 at url.
func waitServing(t *testing.T, url, host string) {
	t.Helper()
	var last string
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			last = err.Error()
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return
		}
		last = resp.Status
	}
	t.Fatalf("%s never answered 200: %s", host, last)
}

func TestCaddyWeightedSplit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405")
	netName := "zyphron-proxy-it-" + suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })

	for _, n := range []string{"a", "b"} {
		run(t, ctx, rt, plan.Container{Service: "whoami-" + n, Name: "zy-it-whoami-" + n + "-" + suffix,
			Image: "traefik/whoami:v1.10", Env: map[string]string{"WHOAMI_NAME": n}, Networks: []string{netName}})
	}
	adminPort, httpPort := freePort(t), freePort(t)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["127.0.0.1:` + fmt.Sprint(adminPort) + `"]}}`
	run(t, ctx, rt, plan.Container{Service: "caddy", Name: "zy-it-caddy-" + suffix, Image: "caddy:2.11-alpine",
		Networks: []string{netName},
		Command:  []string{"sh", "-c", "echo '" + boot + "' > /tmp/boot.json && caddy run --config /tmp/boot.json"},
		Ports: []plan.Port{
			{HostIP: "127.0.0.1", Host: adminPort, Container: 2019},
			{HostIP: "127.0.0.1", Host: httpPort, Container: 80},
		}})

	c := Client{Admin: fmt.Sprintf("http://127.0.0.1:%d", adminPort)}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := c.Current(ctx); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}

	a := Applier{Client: c, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{fmt.Sprintf("127.0.0.1:%d", adminPort)}, HTTPPort: 80, AccessLog: true}}
	route := func(wa, wb int) []plan.Route {
		return []plan.Route{{Hosts: []string{"split.test"}, Upstreams: []plan.Upstream{
			{Service: "whoami-a", Port: 80, Weight: wa}, {Service: "whoami-b", Port: 80, Weight: wb}}}}
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/", httpPort)

	if err := a.Apply(ctx, route(90, 10)); err != nil {
		t.Fatalf("apply 90/10: %v", err)
	}
	// The first config opens :80; Docker's published port can drop a
	// connection (EOF) until the container's listener is reachable.
	waitServing(t, url, "split.test")
	if got := share(t, url, "split.test", "b", 1000); got < 0.05 || got > 0.15 {
		t.Fatalf("90/10 split: share of b = %.3f, want 0.05..0.15", got)
	}
	if err := a.Apply(ctx, route(0, 100)); err != nil {
		t.Fatalf("apply 0/100: %v", err)
	}
	if got := share(t, url, "split.test", "b", 200); got != 1 {
		t.Fatalf("0/100 split: share of b = %.3f, want 1", got)
	}
	// A host with no route is a 404, not Caddy's empty 200.
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Host = "nobody.test"
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown host: %v %v", err, resp)
	}
	// A config Caddy rejects leaves the running config in place.
	if err := ApplyWithRetry(ctx, c, []byte(`{"apps":{"http":{"servers":{"x":{"listen":["not a port"]}}}}}`), 1); err == nil {
		t.Fatal("caddy accepted an invalid config")
	}
	if got := share(t, url, "split.test", "b", 50); got != 1 {
		t.Fatalf("after rejected load the old config should still serve: share b = %.3f", got)
	}
}

// The agent's release analysis reads which upstream served each request from
// Caddy's access log file.
func TestCaddyAccessLogHasUpstream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405")
	netName := "zyphron-log-it-" + suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })
	web := "zy-log-web-" + suffix
	run(t, ctx, rt, plan.Container{Service: web, Name: web, Image: "traefik/whoami:v1.10", Networks: []string{netName}})

	logDir := t.TempDir()
	adminPort, httpPort := freePort(t), freePort(t)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["127.0.0.1:` + fmt.Sprint(adminPort) + `"]}}`
	run(t, ctx, rt, plan.Container{Service: "caddy-log", Name: "zy-log-caddy-" + suffix, Image: "caddy:2.11-alpine",
		Networks: []string{netName},
		Command:  []string{"sh", "-c", "echo '" + boot + "' > /tmp/boot.json && caddy run --config /tmp/boot.json"},
		Volumes:  []plan.Mount{{Source: logDir, Target: "/logs"}},
		Ports: []plan.Port{
			{HostIP: "127.0.0.1", Host: adminPort, Container: 2019},
			{HostIP: "127.0.0.1", Host: httpPort, Container: 80},
		}})
	c := Client{Admin: fmt.Sprintf("http://127.0.0.1:%d", adminPort)}
	deadline := time.Now().Add(30 * time.Second)
	for _, err := c.Current(ctx); err != nil; _, err = c.Current(ctx) {
		if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	a := Applier{Client: c, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{fmt.Sprintf("127.0.0.1:%d", adminPort)},
			HTTPPort: 80, AccessLog: true, AccessLogFile: "/logs/access.log"}}
	if err := a.Apply(ctx, []plan.Route{{Hosts: []string{"log.test"},
		Upstreams: []plan.Upstream{{Service: web, Port: 80, Weight: 1}}}}); err != nil {
		t.Fatal(err)
	}

	tailCtx, stop := context.WithCancel(ctx)
	defer stop()
	samples := make(chan metrics.Sample, 10)
	go func() { _ = metrics.Tail(tailCtx, filepath.Join(logDir, "access.log"), samples) }()
	time.Sleep(300 * time.Millisecond)
	share(t, fmt.Sprintf("http://127.0.0.1:%d/", httpPort), "log.test", "", 3) // fails the test unless all are 200
	select {
	case s := <-samples:
		if s.Upstream != web+":80" || s.Status != 200 || s.Duration <= 0 {
			t.Fatalf("sample = %+v", s)
		}
	case <-time.After(10 * time.Second):
		b, _ := os.ReadFile(filepath.Join(logDir, "access.log"))
		t.Fatalf("no sample from the access log; file:\n%s", b)
	}
}

// The agent's readiness probe reaches version containers through Caddy, which is
// on the service network (the host may not be: Docker Desktop).
func TestCaddyProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405")
	netName := "zyphron-probe-it-" + suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })
	app := "zy-it-probe-app-" + suffix
	run(t, ctx, rt, plan.Container{Service: "app", Name: app, Image: "traefik/whoami:v1.10", Networks: []string{netName}})
	adminPort, probePort := freePort(t), freePort(t)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["127.0.0.1:` + fmt.Sprint(adminPort) + `"]}}`
	run(t, ctx, rt, plan.Container{Service: "caddy", Name: "zy-it-probe-caddy-" + suffix, Image: "caddy:2.11-alpine",
		Networks: []string{netName},
		Command:  []string{"sh", "-c", "echo '" + boot + "' > /tmp/boot.json && caddy run --config /tmp/boot.json"},
		Ports: []plan.Port{
			{HostIP: "127.0.0.1", Host: adminPort, Container: 2019},
			{HostIP: "127.0.0.1", Host: probePort, Container: 2020},
		}})
	c := Client{Admin: fmt.Sprintf("http://127.0.0.1:%d", adminPort)}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := c.Current(ctx); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	a := Applier{Client: c, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{fmt.Sprintf("127.0.0.1:%d", adminPort)},
			HTTPPort: 80, ProbeListen: "0.0.0.0:2020"}}
	if err := a.Apply(ctx, nil); err != nil {
		t.Fatal(err)
	}
	pr := Prober{Addr: fmt.Sprintf("http://127.0.0.1:%d", probePort)}
	code, err := pr.Probe(ctx, app+":80", "/health")
	if err != nil || code != 200 {
		t.Fatalf("probe of a serving app = %d, %v", code, err)
	}
	if code, err := pr.Probe(ctx, "zy-it-nothing-"+suffix+":80", "/"); err != nil || code != 502 {
		t.Fatalf("probe of a missing app = %d, %v (want 502)", code, err)
	}
}

// Header rules and redirects as a real Caddy carries them out.
func TestCaddyHTTPRules(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405")
	netName, web, api := "zyphron-rules-it-"+suffix, "zy-rules-web-"+suffix, "zy-rules-api-"+suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })
	for _, n := range []string{web, api} {
		run(t, ctx, rt, plan.Container{Service: n, Name: n, Image: "traefik/whoami:v1.10", Env: map[string]string{"WHOAMI_NAME": n}, Networks: []string{netName}})
	}
	adminPort, httpPort := freePort(t), freePort(t)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["127.0.0.1:` + fmt.Sprint(adminPort) + `"]}}`
	run(t, ctx, rt, plan.Container{Service: "caddy-rules", Name: "zy-rules-caddy-" + suffix, Image: "caddy:2.11-alpine",
		Env:      map[string]string{"DNS_TOKEN": "s3cret"},
		Networks: []string{netName},
		Command:  []string{"sh", "-c", "echo '" + boot + "' > /tmp/boot.json && caddy run --config /tmp/boot.json"},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019},
			{HostIP: "127.0.0.1", Host: httpPort, Container: 80}}})
	c := Client{Admin: fmt.Sprintf("http://127.0.0.1:%d", adminPort)}
	deadline := time.Now().Add(30 * time.Second)
	for _, err := c.Current(ctx); err != nil; _, err = c.Current(ctx) {
		if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	rules := &plan.HTTPRules{
		RequestHeaders: map[string]string{"X-Real-IP": "{client_ip}", "X-Site": "{scheme}://{host}", "Cf-Connecting-Ip": "",
			"X-Leak": `{env.DNS_TOKEN} \{env.DNS_TOKEN} {{env.DNS_TOKEN}}`},
		ResponseHeaders: map[string]string{"Content-Type": "text/x-rule", "Via": "", "Report-To": `{"group":"a"}`, "X-Api": "0"},
		Redirects: []plan.Redirect{
			{From: "/old", To: "/new"},
			{From: "/docs/*", To: "https://docs.example.com/v2/*", Status: 301},
			{From: "www.rules.test/*", To: "https://rules.test/*", Status: 308},
			{From: "/gone/*", To: "/?from=gone"},
		},
		Compress: true,
		Paths: []plan.PathRule{
			{Path: "/api/v1/admin*", Status: 404},
			{Path: "/api/v1/*", Header: "X-Api", Value: "1"},
			{Path: "/api/v1/*", Service: api, Port: 80, StripPrefix: true},
			{Path: "/raw/*", Service: api, Port: 80},
		}}
	if err := rules.Validate(); err != nil {
		t.Fatal(err)
	}
	a := Applier{Client: c, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{fmt.Sprintf("127.0.0.1:%d", adminPort)}, HTTPPort: 80, AccessLog: true}}
	if err := a.Apply(ctx, []plan.Route{{Hosts: []string{"rules.test", "www.rules.test"}, HTTP: rules,
		Upstreams: []plan.Upstream{{Service: web, Port: 80, Weight: 1}}}}); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", httpPort)
	waitServing(t, base+"/", "rules.test")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(host, path string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, base+path, nil)
		req.Host = host
		req.Header.Set("Cf-Connecting-Ip", "6.6.6.6")
		req.Header.Set("X-Real-Ip", "6.6.6.6")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	resp, body := get("rules.test", "/")
	if strings.Contains(body, "6.6.6.6") || !strings.Contains(body, "X-Real-Ip: ") || !strings.Contains(body, "X-Site: http://rules.test") {
		t.Errorf("request headers:\n%s", body)
	}
	if strings.Contains(body, "s3cret") {
		t.Errorf("a header value read Caddy's environment:\n%s", body)
	}
	if h := resp.Header; h.Get("Content-Type") != "text/x-rule" || h.Get("Via") != "" || h.Get("Report-To") != `{"group":"a"}` {
		t.Errorf("response headers %v", h)
	}
	for _, r := range []struct {
		host, path string
		status     int
		to         string
	}{
		{"rules.test", "/old?a=1", 302, "/new?a=1"},
		{"rules.test", "/docs/a%20b/c?x=%2F", 301, "https://docs.example.com/v2/a%20b/c?x=%2F"},
		{"www.rules.test", "/p?q=1", 308, "https://rules.test/p?q=1"},
		{"rules.test", "/gone/x?y=1", 302, "/?from=gone"},
		{"rules.test", "/older", 200, ""},
		{"rules.test", "/new", 200, ""},
		{"rules.test", "/api/v1/admin/users", 404, ""},
		{"rules.test", "/api/v1/%61dmin", 404, ""},
		{"rules.test", "/api/v1//admin", 404, ""},
		{"rules.test", "/API/v1/x/../admin", 404, ""},
	} {
		if resp, _ := get(r.host, r.path); resp.StatusCode != r.status || resp.Header.Get("Location") != r.to {
			t.Errorf("%s%s: %d %q, want %d %q", r.host, r.path, resp.StatusCode, resp.Header.Get("Location"), r.status, r.to)
		}
	}
	for _, r := range []struct{ path, name, sees, header string }{
		{"/api/v1/users?q=a%20b", api, "GET /users?q=a%20b HTTP", "1"},
		{"/api/v1/", api, "GET / HTTP", "1"},
		{"/api/v1/a%2Fb", api, "GET /a%2Fb HTTP", "1"},
		{"/raw/x", api, "GET /raw/x HTTP", "0"},
		{"/api/v2/x", web, "GET /api/v2/x HTTP", "0"},
	} {
		resp, body := get("rules.test", r.path)
		if !strings.Contains(body, "Name: "+r.name) || !strings.Contains(body, r.sees) || resp.Header.Get("X-Api") != r.header {
			t.Errorf("%s: X-Api %q, want %s seeing %q:\n%s", r.path, resp.Header.Get("X-Api"), r.name, r.sees, body)
		}
		if strings.Contains(body, "6.6.6.6") {
			t.Errorf("%s: the request header rules do not hold on a path", r.path)
		}
	}
}
