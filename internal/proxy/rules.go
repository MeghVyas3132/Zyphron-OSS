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

// httpHandlers are the handlers that run before a route's proxy.
func httpHandlers(r *plan.HTTPRules) []any {
	out := []any{}
	if r == nil {
		return out
	}
	if h := headerOps(r.ResponseHeaders); h != nil {
		h["deferred"] = true // after the app's own headers, so the rule wins
		out = append(out, map[string]any{"handler": "headers", "response": h})
	}
	if len(r.Redirects) > 0 {
		routes := make([]any, 0, len(r.Redirects))
		for _, rd := range r.Redirects {
			routes = append(routes, redirectRoute(rd))
		}
		out = append(out, map[string]any{"handler": "subroute", "routes": routes})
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
