package plan

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// HTTPRules is what Caddy does to a service's requests and answers besides
// proxying them.
type HTTPRules struct {
	// RequestHeaders are set on requests to the app, ResponseHeaders on its
	// answers; an empty value removes the header. {client_ip}, {host} and
	// {scheme} in a value stand for the request's.
	RequestHeaders  map[string]string `json:"request_headers,omitempty"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty"`
	// Redirects are tried in order, before the app.
	Redirects []Redirect `json:"redirects,omitempty"`
	// Paths are tried in order, after the redirects and before the app; the
	// first that answers wins.
	Paths []PathRule `json:"paths,omitempty"`
	// Compress compresses text answers the app did not (zstd, gzip). Off by
	// default: an object store's signed answers must pass as they are.
	Compress bool `json:"compress,omitempty"`
}

// PathRule treats one path, or everything under one, apart from the app. It
// does one of three things: hand the request to another service or container
// (Service and Port), answer with Status, or set Header on the answer and let
// the request go on.
type PathRule struct {
	Path string `json:"path"` // "/robots.txt", "/api/*" or "/app.*"
	// Service is a service of the plan ("<project>-<service>") or an adopted container.
	Service     string `json:"service,omitempty"`
	Port        int    `json:"port,omitempty"`
	StripPrefix bool   `json:"strip_prefix,omitempty"` // "/api/*": the service sees /x for /api/x
	Status      int    `json:"status,omitempty"`
	Header      string `json:"header,omitempty"`
	Value       string `json:"value,omitempty"`
	// Upstreams is Service resolved to running containers, by the agent only: a
	// plan that sets it is refused.
	Upstreams []Upstream `json:"upstreams,omitempty"`
}

func (r PathRule) validate() error {
	prefix, wild := strings.CutSuffix(r.Path, "*")
	does := 0
	for _, x := range []bool{r.Service != "" || r.Port != 0, r.Status != 0, r.Header != ""} {
		if x {
			does++
		}
	}
	switch {
	case !strings.HasPrefix(r.Path, "/"):
		return errors.New("the path must start with /")
	case strings.ContainsAny(prefix, "*?#{}\\ ") || strings.Contains(prefix, "//") || strings.ContainsFunc(prefix, func(c rune) bool { return c < ' ' || c == 0x7f }):
		return errors.New("the path must be plain, or end in *")
	case r.Upstreams != nil:
		return errors.New("upstreams cannot be set")
	case does != 1:
		return errors.New("want a service and its port, a status, or a header")
	case r.Status != 0 && (r.Status < 400 || r.Status > 599):
		return fmt.Errorf("status %d: want 400 to 599", r.Status)
	case (r.Service != "" || r.Port != 0) && (!dockerName.MatchString(r.Service) || r.Port < 1 || r.Port > 65535):
		return errors.New("want NAME:PORT, a service (<project>-<service>) or an adopted container")
	case r.StripPrefix && (r.Service == "" || !wild || !strings.HasSuffix(prefix, "/") || prefix == "/"):
		return errors.New("strip needs a service and a path such as /api/*")
	case r.Header != "" && r.Value == "":
		return errors.New("the header needs a value")
	}
	return nil
}

// Redirect answers requests for From with a redirect to To; the query is kept.
type Redirect struct {
	// From is a path ("/old"), or everything under one ("/old/*"), on every
	// host of the service or, with a host in front ("www.example.com/*"), on one.
	From string `json:"from"`
	// To is a path or an http(s) URL. When From ends in /* it may too: what
	// the star matched is carried over.
	To     string `json:"to"`
	Status int    `json:"status,omitempty"` // 301, 302, 307 or 308; 0 is 302
}

// Split returns From's host ("" for any) and path.
func (r Redirect) Split() (host, path string) {
	i := strings.IndexByte(r.From, '/')
	if i < 0 {
		return r.From, ""
	}
	return r.From[:i], r.From[i:]
}

var headerName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")

// ownHeaders frame the message or belong to the connection: changing them
// breaks it.
var ownHeaders = map[string]bool{"connection": true, "content-length": true, "transfer-encoding": true, "upgrade": true,
	"te": true, "trailer": true, "keep-alive": true}

// Validate reports the first rule Caddy could not follow.
func (h *HTTPRules) Validate() error {
	if h == nil {
		return nil
	}
	maps := []map[string]string{h.RequestHeaders, h.ResponseHeaders}
	for _, r := range h.Paths {
		if r.Header != "" {
			maps = append(maps, map[string]string{r.Header: r.Value})
		}
	}
	for _, m := range maps {
		for k, v := range m {
			switch {
			case !headerName.MatchString(k):
				return fmt.Errorf("%q is not a header name", k)
			case ownHeaders[strings.ToLower(k)]:
				return fmt.Errorf("header %s belongs to the connection and cannot be changed", k)
			case strings.ContainsFunc(v, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }):
				return fmt.Errorf("header %s: control characters in its value", k)
			}
		}
	}
	for _, r := range h.Paths {
		if err := r.validate(); err != nil {
			return fmt.Errorf("path %s: %w", r.Path, err)
		}
	}
	for _, r := range h.Redirects {
		if err := r.validate(); err != nil {
			return fmt.Errorf("redirect %s to %s: %w", r.From, r.To, err)
		}
	}
	return nil
}

func (r Redirect) validate() error {
	host, path := r.Split()
	if host != "" {
		if err := validHost(host); err != nil {
			return err
		}
	}
	prefix, wild := strings.CutSuffix(path, "/*")
	toPrefix, toWild := strings.CutSuffix(r.To, "/*")
	switch {
	case path == "":
		return errors.New("from needs a path (use /* for everything)")
	case strings.ContainsAny(prefix, "*?#{}\\ ") || strings.Contains(prefix, "//"):
		return errors.New("from must be a plain path, or end in /*")
	case strings.ContainsAny(toPrefix, "*{}\\ ") || strings.ContainsFunc(toPrefix, func(c rune) bool { return c < ' ' || c == 0x7f }):
		return errors.New("to must be a plain path or URL, or end in /*")
	case toWild && !wild:
		return errors.New("to ends in /* but from does not")
	case toWild && toPrefix == "":
		// Its answer could start with //, which browsers read as another host.
		return errors.New("write the full address, such as https://example.com/*")
	case toWild && strings.ContainsAny(toPrefix, "?#"):
		return errors.New("to cannot have a query and end in /*")
	case r.Status != 0 && r.Status != 301 && r.Status != 302 && r.Status != 307 && r.Status != 308:
		return fmt.Errorf("status %d: want 301, 302, 307 or 308", r.Status)
	}
	u, err := url.Parse(toPrefix)
	if err != nil {
		return err
	}
	local := strings.HasPrefix(toPrefix, "/") && !strings.HasPrefix(toPrefix, "//")
	if !local && ((u.Scheme != "http" && u.Scheme != "https") || u.Host == "") {
		return errors.New("to must be a path starting with / or an http(s) URL")
	}
	return nil
}
