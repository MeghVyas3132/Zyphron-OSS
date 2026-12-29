package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Client talks to Caddy's admin API.
type Client struct {
	// Admin is the admin endpoint: http://127.0.0.1:2019, or unix:///path/to/admin.sock
	// (preferred on Linux: app containers cannot reach a socket on the host).
	Admin string
	HTTP  *http.Client // optional; defaults to a client with a 10 s timeout
}

// clients holds one HTTP client per admin endpoint: Client is a value made
// per call, and a transport per call would open (and leave idle) a new
// connection each time.
var clients sync.Map // admin endpoint -> *http.Client

func (c Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	if hc, ok := clients.Load(c.Admin); ok {
		return hc.(*http.Client)
	}
	hc := &http.Client{Timeout: 10 * time.Second,
		// A probed app that redirects, to https say, has answered.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if sock, ok := strings.CutPrefix(c.Admin, "unix://"); ok {
		hc.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}, IdleConnTimeout: time.Minute, MaxIdleConnsPerHost: 128}
	}
	hc2, _ := clients.LoadOrStore(c.Admin, hc)
	return hc2.(*http.Client)
}

// base is the URL prefix for admin requests.
func (c Client) base() string {
	if strings.HasPrefix(c.Admin, "unix://") {
		return "http://caddy-admin"
	}
	return strings.TrimRight(c.Admin, "/")
}

// Load replaces Caddy's whole config. Caddy applies it atomically: on error the
// running config stays in place.
func (c Client) Load(ctx context.Context, cfg []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+"/load", bytes.NewReader(cfg))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("caddy load: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("caddy load: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}

// Current returns Caddy's running config.
func (c Client) Current(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+"/config/", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return nil, fmt.Errorf("caddy config: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("caddy config: %s: %s", resp.Status, b)
	}
	return b, nil
}

// ApplyWithRetry loads cfg, retrying with a short backoff. It never sends an
// empty config.
func ApplyWithRetry(ctx context.Context, c Client, cfg []byte, attempts int) error {
	if len(bytes.TrimSpace(cfg)) == 0 {
		return errors.New("refusing to load an empty Caddy config")
	}
	var err error
	for i := 0; i < attempts; i++ {
		if err = c.Load(ctx, cfg); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(i+1) * 100 * time.Millisecond):
		}
	}
	return fmt.Errorf("after %d attempts: %w", attempts, err)
}

// Applier builds and loads the config for a set of routes.
type Applier struct {
	Client       Client
	UpstreamAddr func(service string, port int) string
	Options      Options
}

// SetWildcard changes the wildcard certificate the next Apply asks for.
func (a *Applier) SetWildcard(w *Wildcard) { a.Options.Wildcard = w }

// Apply renders routes and loads them into Caddy.
func (a *Applier) Apply(ctx context.Context, routes []plan.Route) error {
	cfg, err := BuildConfig(routes, a.UpstreamAddr, a.Options)
	if err != nil {
		return err
	}
	return ApplyWithRetry(ctx, a.Client, cfg, 3)
}

// Prober sends readiness probes through Caddy's probe server (Options.ProbeListen).
type Prober struct {
	// Addr is the probe server as the agent reaches it: http://127.0.0.1:2020 or
	// unix:///run/zyphron/caddy/probe.sock.
	Addr string
}

// Probe GETs path on upstream (host:port) and returns the status code; Caddy
// answers 502 when the upstream cannot be reached.
func (p Prober) Probe(ctx context.Context, upstream, path string) (int, error) {
	code, _, err := p.ProbeBody(ctx, upstream, path)
	return code, err
}

// ProbeBody is Probe plus the first 4 KiB of the answer's body.
func (p Prober) ProbeBody(ctx context.Context, upstream, path string) (int, string, error) {
	return p.probe(ctx, upstream, path, "")
}

// ProbeAuth is Probe with a bearer token (the self-deploy keeper's /v1/whoami).
func (p Prober) ProbeAuth(ctx context.Context, upstream, path, token string) (int, error) {
	code, _, err := p.probe(ctx, upstream, path, token)
	return code, err
}

func (p Prober) probe(ctx context.Context, upstream, path, token string) (int, string, error) {
	c := Client{Admin: p.Addr}
	base := c.base()
	if base == "http://caddy-admin" {
		base = "http://caddy-probe"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set(ProbeHeader, upstream)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("probe %s: %w", upstream, err)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode, string(body), nil
}
