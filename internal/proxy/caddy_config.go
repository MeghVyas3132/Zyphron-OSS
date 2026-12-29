// Package proxy turns plan routes into Caddy JSON config and loads it through
// Caddy's admin API.
package proxy

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Options controls the parts of the Caddy config that are not routes.
type Options struct {
	AdminListen  string   // e.g. "localhost:2019" or "unix//run/zyphron/caddy-admin.sock"
	AdminOrigins []string // allowed admin origins when Caddy is reached through a mapped port
	HTTPPort     int
	HTTPSPort    int
	AutoHTTPS    bool // let Caddy obtain certificates and redirect HTTP to HTTPS
	// ACME is the certificate authority (zero: Caddy's defaults, Let's Encrypt
	// then ZeroSSL). Certificates are obtained on demand, at a host's first
	// handshake, for hosts the ask check allows.
	ACME ACME
	// AskListen is where Caddy answers its own ask check, inside its container
	// (default 127.0.0.1:7801). It allows exactly the hosts of the loaded routes.
	// Set without AutoHTTPS, it serves the check for another edge in front of
	// this Caddy that terminates TLS (staging behind an existing proxy).
	AskListen string
	// Wildcard, when set, covers the base domain with one DNS-01 certificate.
	Wildcard *Wildcard
	// CloudflareRanges are Cloudflare's addresses: while any route is
	// Cloudflare-proxied, Caddy takes the client's address from
	// CF-Connecting-IP on requests from them (and only from them).
	CloudflareRanges []string
	// Proxies are the addresses of a proxy in front of this Caddy: what it says
	// of the client's address and of https is believed.
	Proxies []string
	// InternalListen, when set (e.g. ":7800", published on the host's
	// loopback), serves the Internal route there for the agent, host or not.
	InternalListen string
	AccessLog      bool // JSON access logs with the chosen upstream, for canary analysis
	// AccessLogFile writes the access log to this file (rolled at 20 MB, 3 kept)
	// for the agent's tailer; empty means Caddy's default output (stderr).
	AccessLogFile string
	// ProbeListen adds a server (e.g. "unix//run/zyphron/caddy/probe.sock") that
	// forwards a request to the upstream named in its X-Zyphron-Upstream header:
	// the agent's readiness probe, which reaches version containers through
	// Caddy's network. Never on a public address.
	ProbeListen string
}

// ACME says where certificates come from.
type ACME struct {
	CA           string   // directory URL; "" for Caddy's defaults
	Email        string   // account contact, for expiry notices
	TrustedRoots []string // PEM files the CA's own TLS is checked against (tests: Pebble)
}

// DefaultAskListen is where Caddy answers its on-demand ask check.
const DefaultAskListen = "127.0.0.1:7801"

// ProbeHeader names the upstream (host:port) a probe request goes to.
const ProbeHeader = "X-Zyphron-Upstream"

const accessLogger = "zyphron_access"

// BuildConfig renders the complete Caddy config for routes. It fails rather than
// return a partial config.
func BuildConfig(routes []plan.Route, upstreamAddr func(service string, port int) string, o Options) ([]byte, error) {
	caddyRoutes := make([]any, 0, len(routes))
	var internal any // the proxy handler of the Internal route
	for i, r := range routes {
		if len(r.Hosts) == 0 {
			return nil, fmt.Errorf("route %d has no hosts", i)
		}
		if len(r.Upstreams) == 0 && !r.Down {
			return nil, fmt.Errorf("route %d (%s) has no upstreams", i, r.Hosts[0])
		}
		var proxy map[string]any
		if len(r.Upstreams) > 0 {
			proxy = proxyHandler(r.Upstreams, r.HTTP, upstreamAddr)
		} else {
			proxy = map[string]any{"handler": "static_response", "status_code": 503, "body": "This site is starting again. Try once more in a moment.\n",
				"headers": map[string][]string{"Retry-After": {"10"}, "Cache-Control": {"no-store"}}}
		}
		handlers := httpHandlers(r.HTTP)
		logged := func(proxy map[string]any) []any {
			if !o.AccessLog {
				return []any{proxy}
			}
			return []any{map[string]any{"handler": "log_append", "key": "upstream", "value": "{http.reverse_proxy.upstream.hostport}"}, proxy}
		}
		if r.HTTP != nil && len(r.HTTP.Paths) > 0 {
			handlers = append(handlers, map[string]any{"handler": "subroute", "routes": pathRoutes(r.HTTP, upstreamAddr, logged)})
		}
		handlers = append(handlers, logged(proxy)...)
		if r.Internal {
			internal = proxy
		}
		caddyRoutes = append(caddyRoutes, map[string]any{
			"match":    []any{map[string]any{"host": r.Hosts}},
			"handle":   handlers,
			"terminal": true,
		})
	}

	// Hosts with no route get 404 rather than Caddy's empty 200, which a probe
	// or a person would take for a live site.
	caddyRoutes = append(caddyRoutes, map[string]any{
		"handle": []any{map[string]any{"handler": "static_response", "status_code": 404, "body": "No site is served at this address.\n"}},
	})

	server := map[string]any{"listen": []string{":" + strconv.Itoa(orDefault(o.HTTPPort, 80))}, "routes": caddyRoutes}
	if len(o.CloudflareRanges) > 0 && slices.ContainsFunc(routes, func(r plan.Route) bool { return r.Cloudflare }) {
		server["trusted_proxies"] = map[string]any{"source": "static", "ranges": o.CloudflareRanges}
		server["client_ip_headers"] = []string{"CF-Connecting-IP"}
	}
	if len(o.Proxies) > 0 {
		headers := []string{"X-Forwarded-For"}
		ranges := slices.Clone(o.Proxies)
		if t, ok := server["trusted_proxies"].(map[string]any); ok {
			ranges = append(ranges, t["ranges"].([]string)...)
			headers = append([]string{"CF-Connecting-IP"}, headers...)
		}
		server["trusted_proxies"] = map[string]any{"source": "static", "ranges": ranges}
		server["client_ip_headers"] = headers
	}
	servers := map[string]any{"zyphron": server}
	if o.InternalListen != "" && internal != nil {
		servers["zyphron_internal"] = map[string]any{"listen": []string{o.InternalListen},
			"automatic_https": map[string]any{"disable": true}, "routes": []any{map[string]any{"handle": []any{internal}}}}
	}
	apps := map[string]any{"http": map[string]any{
		"http_port": orDefault(o.HTTPPort, 80), "https_port": orDefault(o.HTTPSPort, 443), "servers": servers,
	}}
	if o.AutoHTTPS {
		// HTTPS only: Caddy's automatic redirect server answers port 80 and its
		// ACME HTTP challenges.
		server["listen"] = []string{":" + strconv.Itoa(orDefault(o.HTTPSPort, 443))}
		askListen := o.AskListen
		if askListen == "" {
			askListen = DefaultAskListen
		}
		servers["zyphron_ask"] = askServer(askListen, routes)
		if o.Wildcard != nil {
			if err := o.Wildcard.DNS.Validate(); err != nil {
				return nil, err
			}
			if o.Wildcard.SecretFile == "" {
				return nil, fmt.Errorf("%w: %s has no secret file", ErrDNSProvider, o.Wildcard.DNS.Name)
			}
		}
		apps["tls"] = tlsApp(o.ACME, o.Wildcard, askListen, routes)
	} else {
		server["automatic_https"] = map[string]any{"disable": true}
		if o.AskListen != "" {
			servers["zyphron_ask"] = askServer(o.AskListen, routes)
		}
	}
	cfg := map[string]any{"apps": apps}
	if o.ProbeListen != "" {
		cfg["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)["zyphron_probe"] = map[string]any{
			"listen":          []string{o.ProbeListen},
			"automatic_https": map[string]any{"disable": true},
			"routes": []any{map[string]any{"handle": []any{map[string]any{
				"handler":   "reverse_proxy",
				"upstreams": []any{map[string]any{"dial": "{http.request.header." + ProbeHeader + "}"}},
				"transport": map[string]any{"protocol": "http", "dial_timeout": "2s", "response_header_timeout": "4s"},
			}}}},
		}
	}
	if o.AccessLog {
		server["logs"] = map[string]any{"default_logger_name": accessLogger}
		cfg["logging"] = map[string]any{"logs": map[string]any{
			accessLogger: accessLog(o.AccessLogFile),
		}}
	}
	if o.AdminListen != "" {
		admin := map[string]any{"listen": o.AdminListen}
		if len(o.AdminOrigins) > 0 {
			admin["origins"] = o.AdminOrigins
		}
		cfg["admin"] = admin
	}
	return json.Marshal(cfg)
}

// maxInFlight is how many requests one app may have open at once, over all of its
// copies; websockets count too. Past it, visitors of that app get a 503.
// Without it the requests an overloaded app does not answer pile up
// in Caddy until it runs out of memory, and every other site goes down with it.
const maxInFlight = 1000

// proxyHandler passes requests to one of ups.
func proxyHandler(upstreams []plan.Upstream, rules *plan.HTTPRules, upstreamAddr func(service string, port int) string) map[string]any {
	ups := make([]any, 0, len(upstreams))
	weights := make([]int, 0, len(upstreams))
	for _, u := range upstreams {
		ups = append(ups, map[string]any{"dial": upstreamAddr(u.Service, u.Port), "max_requests": maxInFlight / len(upstreams)})
		weights = append(weights, u.Weight)
	}
	proxy := map[string]any{
		"handler":   "reverse_proxy",
		"upstreams": ups,
		"load_balancing": map[string]any{
			"selection_policy": map[string]any{"policy": "weighted_round_robin", "weights": weights},
			// Retry another (or the same) upstream for a few seconds rather than
			// fail a request while an upstream restarts or is being retired.
			"try_duration": "5s",
		},
		// An app that closes an idle connection (Node: after 5 seconds) just as
		// Caddy reuses it fails that request, and a POST is not sent twice. So
		// Caddy lets go first.
		"transport": map[string]any{"protocol": "http",
			"keep_alive": map[string]any{"idle_timeout": "4s", "max_idle_conns_per_host": 512}},
		// Every change of any app loads a new configuration. Without this Caddy
		// then closes the websockets of all of them.
		"stream_close_delay": "24h",
	}
	// Health checks choose between upstreams. With only one there is no choice:
	// marking it down after one broken connection would fail every visitor for
	// ten seconds, where trying it again serves them.
	if len(ups) > 1 {
		// No active checks: the agent asks every copy for its health path and
		// leaves out those that fail, never all of them. Caddy would want a 2xx to a
		// request for the container's own name, and an app that redirects it, or
		// refuses that name, would lose every copy at once.
		proxy["health_checks"] = map[string]any{"passive": map[string]any{"fail_duration": "10s"}}
	}
	if rules != nil {
		if h := headerOps(rules.RequestHeaders); h != nil {
			proxy["headers"] = map[string]any{"request": h}
		}
	}
	return proxy
}

func orDefault(v, d int) int {
	if v == 0 {
		return d
	}
	return v
}

func itoa(i int) string { return strconv.Itoa(i) }

func accessLog(file string) map[string]any {
	l := map[string]any{
		"encoder": map[string]any{"format": "json"},
		"include": []string{"http.log.access." + accessLogger},
	}
	if file != "" {
		// 0644 so the agent (and tests running as a normal user) can read it; keep
		// the directory itself private (0700).
		l["writer"] = map[string]any{"output": "file", "filename": file, "mode": "0644", "roll_size_mb": 20, "roll_keep": 3}
	}
	return l
}

// askServer answers Caddy's on-demand check: 200 for the hosts of routes, 404
// for anything else. It lives in Caddy's own memory and is replaced with every
// config, so a removed or unverified host is refused at once.
func askServer(listen string, routes []plan.Route) map[string]any {
	var hosts []string
	for _, r := range routes {
		hosts = append(hosts, r.Hosts...)
	}
	slices.Sort(hosts)
	hosts = slices.Compact(hosts)
	deny := map[string]any{"handle": []any{map[string]any{"handler": "static_response", "status_code": 404}}}
	rs := []any{deny}
	if len(hosts) > 0 {
		allow := map[string]any{
			"match":  []any{map[string]any{"path": []string{"/ask"}, "query": map[string]any{"domain": hosts}}},
			"handle": []any{map[string]any{"handler": "static_response", "status_code": 200}},
		}
		rs = []any{allow, deny}
	}
	return map[string]any{"listen": []string{listen}, "automatic_https": map[string]any{"disable": true}, "routes": rs}
}

func tlsApp(a ACME, w *Wildcard, askListen string, routes []plan.Route) map[string]any {
	perName := func() map[string]any {
		policy := map[string]any{"on_demand": true}
		if a.CA != "" {
			iss := acmeIssuer(a)
			iss["module"] = "acme"
			policy["issuers"] = []any{iss}
		}
		return policy
	}
	policies := []any{perName()}
	app := map[string]any{}
	if w != nil {
		policies = []any{wildcardPolicy(*w, a), perName()}
		// Without this Caddy would get no certificate for names under the
		// wildcard until it has that one, or ever if the DNS provider fails. A
		// name it has a wildcard certificate for never asks for its own.
		if names := namesUnder(w.Domain, routes); len(names) > 0 {
			own := perName()
			own["subjects"] = names
			policies = append([]any{own}, policies...)
		}
		app["certificates"] = map[string]any{"automate": []string{"*." + w.Domain, w.Domain}}
	}
	app["automation"] = map[string]any{
		"policies":  policies,
		"on_demand": map[string]any{"permission": map[string]any{"module": "http", "endpoint": "http://" + askListen + "/ask"}},
	}
	return app
}

// namesUnder lists the routes' hosts a certificate for *.domain covers.
func namesUnder(domain string, routes []plan.Route) []string {
	var out []string
	for _, r := range routes {
		for _, h := range r.Hosts {
			if label, ok := strings.CutSuffix(h, "."+domain); ok && label != "*" && !strings.Contains(label, ".") {
				out = append(out, h)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// acmeIssuer is the ACME issuer settings a gives (CA "" leaves Caddy's default
// directory, Let's Encrypt).
func acmeIssuer(a ACME) map[string]any {
	iss := map[string]any{}
	if a.CA != "" {
		iss["ca"] = a.CA
	}
	if a.Email != "" {
		iss["email"] = a.Email
	}
	if len(a.TrustedRoots) > 0 {
		iss["trusted_roots_pem_files"] = a.TrustedRoots
	}
	return iss
}
