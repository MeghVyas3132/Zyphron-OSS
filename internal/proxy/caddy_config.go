// Package proxy turns plan routes into Caddy JSON config and loads it through
// Caddy's admin API.
package proxy

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Options controls the parts of the Caddy config that are not routes.
type Options struct {
	AdminListen  string   // e.g. "localhost:2019" or "unix//run/zyphron/caddy-admin.sock"
	AdminOrigins []string // allowed admin origins when Caddy is reached through a mapped port
	HTTPPort     int
	HTTPSPort    int
	AutoHTTPS    bool // let Caddy obtain certificates and redirect HTTP to HTTPS
	AccessLog    bool // JSON access logs with the chosen upstream, for canary analysis
	// AccessLogFile writes the access log to this file (rolled at 20 MB, 3 kept)
	// for the agent's tailer; empty means Caddy's default output (stderr).
	AccessLogFile string
	// ProbeListen adds a server (e.g. "unix//run/zyphron/caddy/probe.sock") that
	// forwards a request to the upstream named in its X-Zyphron-Upstream header:
	// the agent's readiness probe, which reaches version containers through
	// Caddy's network. Never on a public address.
	ProbeListen string
}

// ProbeHeader names the upstream (host:port) a probe request goes to.
const ProbeHeader = "X-Zyphron-Upstream"

const accessLogger = "zyphron_access"

// BuildConfig renders the complete Caddy config for routes. It fails rather than
// return a partial config.
func BuildConfig(routes []plan.Route, upstreamAddr func(service string, port int) string, o Options) ([]byte, error) {
	caddyRoutes := make([]any, 0, len(routes))
	for i, r := range routes {
		if len(r.Hosts) == 0 {
			return nil, fmt.Errorf("route %d has no hosts", i)
		}
		if len(r.Upstreams) == 0 {
			return nil, fmt.Errorf("route %d (%s) has no upstreams", i, r.Hosts[0])
		}
		ups := make([]any, 0, len(r.Upstreams))
		weights := make([]int, 0, len(r.Upstreams))
		for _, u := range r.Upstreams {
			ups = append(ups, map[string]any{"dial": upstreamAddr(u.Service, u.Port)})
			weights = append(weights, u.Weight)
		}
		// Active checks only on a path the app declares healthy: probing "/" marks
		// apps whose root redirects or 404s as down. Passive checks always.
		health := map[string]any{"passive": map[string]any{"fail_duration": "10s"}}
		if r.HealthPath != "" {
			health["active"] = map[string]any{"uri": r.HealthPath, "interval": "5s", "timeout": "3s"}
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
			"health_checks": health,
		}
		handlers := []any{}
		if o.AccessLog {
			handlers = append(handlers, map[string]any{
				"handler": "log_append", "key": "upstream", "value": "{http.reverse_proxy.upstream.hostport}",
			})
		}
		handlers = append(handlers, proxy)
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

	listen := []string{":" + strconv.Itoa(orDefault(o.HTTPPort, 80))}
	server := map[string]any{"listen": listen, "routes": caddyRoutes}
	if o.AutoHTTPS {
		server["listen"] = append(listen, ":"+strconv.Itoa(orDefault(o.HTTPSPort, 443)))
	} else {
		server["automatic_https"] = map[string]any{"disable": true}
	}
	cfg := map[string]any{
		"apps": map[string]any{"http": map[string]any{
			"http_port": orDefault(o.HTTPPort, 80), "https_port": orDefault(o.HTTPSPort, 443),
			"servers": map[string]any{"zyphron": server},
		}},
	}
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
