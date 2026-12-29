package proxy

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// placeholders are the ones a header value may use, and Caddy's name for each.
var placeholders = strings.NewReplacer(
	"{client_ip}", "{http.vars.client_ip}",
	"{host}", "{http.request.host}",
	"{scheme}", "{http.request.scheme}",
	// Any other brace is text: Caddy would fill in {env.X} or {file.X} from
	// its own container, which holds the DNS provider's token.
	"{", `\{`, "}", `\}`)

// headerOps renders header rules as Caddy's set and delete operations.
func headerOps(rules map[string]string) map[string]any {
	set, del := map[string]any{}, []string{}
	for _, k := range slices.Sorted(maps.Keys(rules)) {
		if v := rules[k]; v != "" {
			set[http.CanonicalHeaderKey(k)] = []string{placeholders.Replace(v)}
		} else {
			del = append(del, k)
		}
	}
	ops := map[string]any{}
	if len(set) > 0 {
		ops["set"] = set
	}
	if len(del) > 0 {
		ops["delete"] = del
	}
	if len(ops) == 0 {
		return nil
	}
	return ops
}

// responseHeaders applies rules to an answer, after the app's own headers, so
// that the rules win.
func responseHeaders(rules map[string]string) map[string]any {
	h := headerOps(rules)
	h["deferred"] = true
	return map[string]any{"handler": "headers", "response": h}
}

// httpHandlers are the handlers that run before a route's proxy.
func httpHandlers(r *plan.HTTPRules) []any {
	out := []any{}
	if r == nil {
		return out
	}
	// A header that a path sets itself is left to it: this handler has the last
	// word, and would undo the path's.
	own := map[string][]string{}
	for _, p := range r.Paths {
		if k := http.CanonicalHeaderKey(p.Header); k != "" {
			own[k] = append(own[k], p.Path)
		}
	}
	all := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(r.ResponseHeaders)) {
		paths := own[http.CanonicalHeaderKey(k)]
		if paths == nil {
			all[k] = r.ResponseHeaders[k]
			continue
		}
		out = append(out, map[string]any{"handler": "subroute", "routes": []any{map[string]any{
			"match":  []any{map[string]any{"not": []any{map[string]any{"path": paths}}}},
			"handle": []any{responseHeaders(map[string]string{k: r.ResponseHeaders[k]})}}}})
	}
	if len(all) > 0 {
		out = append(out, responseHeaders(all))
	}
	if len(r.Redirects) > 0 {
		routes := make([]any, 0, len(r.Redirects))
		for _, rd := range r.Redirects {
			routes = append(routes, redirectRoute(rd))
		}
		out = append(out, map[string]any{"handler": "subroute", "routes": routes})
	}
	if r.Compress {
		out = append(out, map[string]any{"handler": "encode", "encodings": map[string]any{"zstd": map[string]any{}, "gzip": map[string]any{}},
			"prefer": []string{"zstd", "gzip"}})
	}
	return out
}

func redirectRoute(r plan.Redirect) map[string]any {
	host, path := r.Split()
	match := map[string]any{"path": []string{path}}
	if host != "" {
		match["host"] = []string{host}
	}
	status := r.Status
	if status == 0 {
		status = http.StatusFound
	}
	handle := []any{}
	location := r.To + "{http.request.uri.prefixed_query}"
	if strings.Contains(r.To, "?") {
		location = r.To // its own query
	}
	if to, wild := strings.CutSuffix(r.To, "/*"); wild {
		if prefix := strings.TrimSuffix(path, "/*"); prefix != "" {
			handle = append(handle, map[string]any{"handler": "rewrite", "strip_path_prefix": prefix})
		}
		location = to + "{http.request.uri}" // still escaped, with its query
	}
	handle = append(handle, map[string]any{"handler": "static_response", "status_code": status,
		"headers": map[string]any{"Location": []string{location}}})
	return map[string]any{"match": []any{match}, "handle": handle, "terminal": true}
}

// pathRoutes renders path rules; logged adds what the access log needs.
func pathRoutes(h *plan.HTTPRules, upstreamAddr func(service string, port int) string, logged func(map[string]any) []any) []any {
	out := make([]any, 0, len(h.Paths))
	for _, p := range h.Paths {
		var handle []any
		switch {
		case p.Header != "":
			handle = []any{responseHeaders(map[string]string{p.Header: p.Value})}
		case p.Status != 0:
			handle = []any{map[string]any{"handler": "static_response", "status_code": p.Status}}
		default:
			if p.StripPrefix {
				handle = append(handle, map[string]any{"handler": "rewrite", "strip_path_prefix": strings.TrimSuffix(p.Path, "/*")})
			}
			ups := p.Upstreams
			if len(ups) == 0 { // names a container as it is
				ups = []plan.Upstream{{Service: p.Service, Port: p.Port, Weight: 1}}
			}
			handle = append(handle, logged(proxyHandler(ups, h, upstreamAddr))...)
		}
		out = append(out, map[string]any{"match": []any{map[string]any{"path": []string{p.Path}}}, "handle": handle, "terminal": p.Header == ""})
	}
	return out
}
