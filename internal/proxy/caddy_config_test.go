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
		Hosts: []string{"app.zyphron.example"},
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
	var conns atomic.Int64
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(b)
	}), ConnState: func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}}
	go func() { _ = srv.Serve(l) }()
	defer func() { _ = srv.Close() }()
	if err := (Client{Admin: "unix://" + sock}).Load(context.Background(), []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if got != `POST /load {"x":1}` {
		t.Fatalf("request was %q", got)
	}
	// Calls share one connection pool: no new connection (and no idle one
	// left behind) per call.
	for range 5 {
		if err := (Client{Admin: "unix://" + sock}).Load(context.Background(), []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if n := conns.Load(); n != 1 {
		t.Fatalf("%d connections for 6 calls", n)
	}
}

func TestASingleUpstreamIsNeverMarkedDown(t *testing.T) {
	routes := []plan.Route{{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "web", Port: 80, Weight: 1}}}}
	b, err := BuildConfig(routes, func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) }, Options{})
	if err != nil {
		t.Fatal(err)
	}
	// One upstream is never marked down: there is no other to go to.
	if strings.Contains(string(b), `"passive"`) {
		t.Fatalf("a single upstream can be marked down:\n%s", b)
	}
	// Caddy drops an idle connection before Node (5 s) does.
	if !strings.Contains(string(b), `"idle_timeout":"4s"`) {
		t.Fatalf("no idle timeout:\n%s", b)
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

type tlsConfig struct {
	Apps struct {
		HTTP struct {
			HTTPPort  int `json:"http_port"`
			HTTPSPort int `json:"https_port"`
			Servers   map[string]struct {
				Listen         []string         `json:"listen"`
				AutomaticHTTPS map[string]any   `json:"automatic_https"`
				Routes         []map[string]any `json:"routes"`
			} `json:"servers"`
		} `json:"http"`
		TLS struct {
			Automation struct {
				Policies []struct {
					OnDemand bool             `json:"on_demand"`
					Issuers  []map[string]any `json:"issuers"`
				} `json:"policies"`
				OnDemand struct {
					Permission map[string]any `json:"permission"`
				} `json:"on_demand"`
			} `json:"automation"`
		} `json:"tls"`
	} `json:"apps"`
}

func buildTLS(t *testing.T, routes []plan.Route, o Options) tlsConfig {
	t.Helper()
	b, err := BuildConfig(routes, dockerDNS, o)
	if err != nil {
		t.Fatal(err)
	}
	var c tlsConfig
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// Certificates are obtained at a host's first handshake, and only for hosts the
// ask check allows; the ACME CA is configurable (Pebble in tests).
func TestConfigTLSRoutesUseOnDemand(t *testing.T) {
	c := buildTLS(t, basicRoutes(), Options{AutoHTTPS: true,
		ACME: ACME{CA: "https://pebble:14000/dir", Email: "ops@example.com", TrustedRoots: []string{"/certs/root.pem"}}})
	ps := c.Apps.TLS.Automation.Policies
	if len(ps) != 1 || !ps[0].OnDemand || len(ps[0].Issuers) != 1 {
		t.Fatalf("policies %+v", ps)
	}
	iss := ps[0].Issuers[0]
	roots, _ := iss["trusted_roots_pem_files"].([]any)
	if iss["module"] != "acme" || iss["ca"] != "https://pebble:14000/dir" || iss["email"] != "ops@example.com" ||
		len(roots) != 1 || roots[0] != "/certs/root.pem" {
		t.Fatalf("issuer %v", iss)
	}
	perm := c.Apps.TLS.Automation.OnDemand.Permission
	if perm["module"] != "http" || perm["endpoint"] != "http://127.0.0.1:7801/ask" {
		t.Fatalf("permission %v", perm)
	}
	// Without a CA: Caddy's defaults (Let's Encrypt, then ZeroSSL).
	c = buildTLS(t, basicRoutes(), Options{AutoHTTPS: true})
	if ps := c.Apps.TLS.Automation.Policies; len(ps) != 1 || !ps[0].OnDemand || len(ps[0].Issuers) != 0 {
		t.Fatalf("default policies %+v", ps)
	}
}

// With HTTPS the site server listens on 443 only, and Caddy's automatic
// redirect answers port 80 (and its ACME HTTP challenges). Without HTTPS
// there is no TLS app at all.
func TestConfigRedirectsHTTP(t *testing.T) {
	c := buildTLS(t, basicRoutes(), Options{AutoHTTPS: true, HTTPPort: 8080, HTTPSPort: 8443})
	s := c.Apps.HTTP.Servers["zyphron"]
	if len(s.Listen) != 1 || s.Listen[0] != ":8443" || s.AutomaticHTTPS != nil || c.Apps.HTTP.HTTPPort != 8080 {
		t.Fatalf("https server %+v, http_port %d", s, c.Apps.HTTP.HTTPPort)
	}
	c = buildTLS(t, basicRoutes(), Options{})
	s = c.Apps.HTTP.Servers["zyphron"]
	if len(s.Listen) != 1 || s.Listen[0] != ":80" || s.AutomaticHTTPS["disable"] != true ||
		len(c.Apps.TLS.Automation.Policies) != 0 {
		t.Fatalf("plain server %+v, tls %+v", s, c.Apps.TLS)
	}
	if _, ok := c.Apps.HTTP.Servers["zyphron_ask"]; ok {
		t.Fatal("ask server without HTTPS")
	}
	// Behind another edge that terminates TLS (staging), an explicit
	// AskListen still serves the ask check, for that edge to call.
	c = buildTLS(t, basicRoutes(), Options{AskListen: ":7801"})
	if ask, ok := c.Apps.HTTP.Servers["zyphron_ask"]; !ok || ask.Listen[0] != ":7801" || len(c.Apps.TLS.Automation.Policies) != 0 {
		t.Fatalf("ask server for an edge in front: %+v", ask)
	}
}

// The ask check allows exactly the hosts in the routes loaded with it (the
// plan's hosts and verified custom domains), in Caddy's memory: nothing else
// gets a certificate, and the list changes with each config load.
func TestAskAllowsOnlyServedHosts(t *testing.T) {
	routes := []plan.Route{
		{Hosts: []string{"shop.zyphron.example", "www.shop.example"}, Upstreams: []plan.Upstream{{Service: "shop-web", Port: 8080, Weight: 1}}},
		{Hosts: []string{"api.zyphron.example", "shop.zyphron.example"}, Upstreams: []plan.Upstream{{Service: "shop-api", Port: 3000, Weight: 1}}},
	}
	c := buildTLS(t, routes, Options{AutoHTTPS: true})
	ask, ok := c.Apps.HTTP.Servers["zyphron_ask"]
	if !ok || len(ask.Listen) != 1 || ask.Listen[0] != "127.0.0.1:7801" || ask.AutomaticHTTPS["disable"] != true || len(ask.Routes) != 2 {
		t.Fatalf("ask server %+v", ask)
	}
	b, _ := json.Marshal(ask.Routes[0])
	want := `"domain":["api.zyphron.example","shop.zyphron.example","www.shop.example"]`
	if !strings.Contains(string(b), want) || !strings.Contains(string(b), `"path":["/ask"]`) || !strings.Contains(string(b), `"status_code":200`) {
		t.Fatalf("allow route %s, want %s", b, want)
	}
	if b, _ := json.Marshal(ask.Routes[1]); !strings.Contains(string(b), `"status_code":404`) || strings.Contains(string(b), "match") {
		t.Fatalf("deny route %s", b)
	}
	// No routes: everything is refused.
	c = buildTLS(t, nil, Options{AutoHTTPS: true, AskListen: "0.0.0.0:7801"})
	if ask := c.Apps.HTTP.Servers["zyphron_ask"]; len(ask.Routes) != 1 || ask.Listen[0] != "0.0.0.0:7801" {
		t.Fatalf("ask server with no routes %+v", ask)
	}
}

// Behind Cloudflare the client's address is in CF-Connecting-IP; Caddy takes it
// only from Cloudflare's addresses, and only while some project is proxied.
func TestTrustedProxiesOnlyWhenProxied(t *testing.T) {
	o := Options{CloudflareRanges: []string{"104.16.0.0/13", "2606:4700::/32"}}
	routes := basicRoutes()
	b, err := BuildConfig(routes, dockerDNS, o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "trusted_proxies") || strings.Contains(string(b), "CF-Connecting-IP") {
		t.Fatalf("trust without a proxied project: %s", b)
	}
	routes[0].Cloudflare = true
	b, err = BuildConfig(routes, dockerDNS, o)
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					TrustedProxies  map[string]any `json:"trusted_proxies"`
					ClientIPHeaders []string       `json:"client_ip_headers"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	s := c.Apps.HTTP.Servers["zyphron"]
	ranges, _ := s.TrustedProxies["ranges"].([]any)
	if s.TrustedProxies["source"] != "static" || len(ranges) != 2 || ranges[0] != "104.16.0.0/13" ||
		len(s.ClientIPHeaders) != 1 || s.ClientIPHeaders[0] != "CF-Connecting-IP" {
		t.Fatalf("site server %+v", s)
	}
}

// The agent reaches Zyphron's own server through Caddy's internal listener,
// which follows the server's route (and so the blue-green switch).
func TestInternalListenerFollowsTheServerRoute(t *testing.T) {
	routes := append(basicRoutes(), plan.Route{Hosts: []string{"zyphron.zyphron.example"}, Internal: true,
		Upstreams: []plan.Upstream{{Service: "zyphron-server", Port: 7800, Weight: 1}}})
	b, err := BuildConfig(routes, dockerDNS, Options{AutoHTTPS: true, InternalListen: ":7800"})
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen         []string         `json:"listen"`
					AutomaticHTTPS map[string]any   `json:"automatic_https"`
					Routes         []map[string]any `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	in, ok := c.Apps.HTTP.Servers["zyphron_internal"]
	if !ok || len(in.Listen) != 1 || in.Listen[0] != ":7800" || in.AutomaticHTTPS["disable"] != true || len(in.Routes) != 1 {
		t.Fatalf("internal server %+v", in)
	}
	r, _ := json.Marshal(in.Routes[0])
	if strings.Contains(string(r), `"host"`) || !strings.Contains(string(r), `"dial":"zyphron-server:7800"`) {
		t.Fatalf("internal route %s", r)
	}
	b, _ = BuildConfig(routes, dockerDNS, Options{AutoHTTPS: true})
	if strings.Contains(string(b), "zyphron_internal") {
		t.Fatal("internal listener without InternalListen")
	}
}

// A new configuration must not close the websockets of the one before it, on
// any route.
func TestEveryProxyKeepsWebsocketsOverAReload(t *testing.T) {
	routes := []plan.Route{{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "a", Port: 80, Weight: 1}},
		HTTP: &plan.HTTPRules{Paths: []plan.PathRule{{Path: "/ws/*", Service: "ws", Port: 80}}}}}
	b, err := BuildConfig(routes, dockerDNS, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if n, want := strings.Count(string(b), `"stream_close_delay":"24h"`), strings.Count(string(b), `"handler":"reverse_proxy"`); n != want || want != 2 {
		t.Fatalf("%d of %d proxies keep them:\n%s", n, want, b)
	}
}

func TestHealthChecksBetweenUpstreams(t *testing.T) {
	routes := []plan.Route{{Hosts: []string{"a.example.com"}, HealthPath: "/healthz",
		Upstreams: []plan.Upstream{{Service: "a", Port: 80, Weight: 1}, {Service: "b", Port: 80, Weight: 1}}}}
	b, err := BuildConfig(routes, func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) }, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"passive"`) {
		t.Errorf("a copy that refuses connections is not left out:\n%s", b)
	}
	// Caddy's own check wants a 2xx to a request for the container's name. An app
	// that answers a redirect, or refuses the name, would lose all its copies.
	if strings.Contains(string(b), `"active"`) {
		t.Errorf("Caddy judges copies by rules of its own:\n%s", b)
	}
}

// The rule for one path wins over the one for the whole service, which has
// the last word on every other path.
func TestAPathsHeaderWinsOverTheServices(t *testing.T) {
	b, err := json.Marshal(httpHandlers(&plan.HTTPRules{ResponseHeaders: map[string]string{"cache-control": "no-store", "X-Frame-Options": "DENY"},
		Paths: []plan.PathRule{{Path: "/assets/*", Header: "Cache-Control", Value: "public"}, {Path: "/robots.txt", Status: 404}}}))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"handler":"subroute","routes":[{"handle":[{"handler":"headers","response":{"deferred":true,"set":{"Cache-Control":["no-store"]}}}],"match":[{"not":[{"path":["/assets/*"]}]}]}]},` +
		`{"handler":"headers","response":{"deferred":true,"set":{"X-Frame-Options":["DENY"]}}}]`
	if string(b) != want {
		t.Fatalf("%s", b)
	}
}

// Behind another proxy, an app must hear of https and of the client's address.
func TestBehindAnotherProxy(t *testing.T) {
	r := []plan.Route{{Hosts: []string{"a.example.test"}, Cloudflare: true, Upstreams: []plan.Upstream{{Service: "a", Port: 80, Weight: 1}}}}
	b, err := BuildConfig(r, func(string, int) string { return "a:80" }, Options{Proxies: []string{"172.16.0.0/12"}, CloudflareRanges: []string{"173.245.48.0/20"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `"client_ip_headers":["CF-Connecting-IP","X-Forwarded-For"]`; !strings.Contains(string(b), want) || !strings.Contains(string(b), `["172.16.0.0/12","173.245.48.0/20"]`) {
		t.Fatal(string(b))
	}
	b, err = BuildConfig([]plan.Route{{Hosts: []string{"a.example.test"}, Down: true}}, nil, Options{})
	if err != nil || !strings.Contains(string(b), `"status_code":503`) {
		t.Fatal(string(b), err)
	}
}
