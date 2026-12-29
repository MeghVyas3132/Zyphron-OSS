package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// DashboardUpstream names Zyphron's server in the routes the agent gives Caddy.
const DashboardUpstream = "zyphron-dashboard"

// dashboardRoute is the route of the dashboard's own address. It goes last: a
// service or the owner's own route with the same host comes before it.
func dashboardRoute(d plan.Dashboard) plan.Route {
	r := plan.Route{Hosts: []string{d.Host}, Upstreams: []plan.Upstream{{Service: DashboardUpstream, Port: 1, Weight: 1}},
		// The agent asks the server itself, on this machine: nobody else has to.
		HTTP: &plan.HTTPRules{Paths: []plan.PathRule{{Path: "/v1/agent/*", Status: 404}}}}
	if d.WWW {
		www := "www." + d.Host
		r.Hosts = append(r.Hosts, www)
		r.HTTP.Redirects = []plan.Redirect{{From: www + "/*", To: "https://" + d.Host + "/*", Status: 308}}
	}
	return r
}

// Door lets Caddy, in its container, reach the server, which listens only on
// the host's loopback: a socket in the directory the two share. No port is
// opened, and a host firewall that keeps containers out does not matter.
type Door struct {
	Path string // the same on the host and in Caddy's container
	Log  *slog.Logger

	mu sync.Mutex
	ln net.Listener
}

// Open listens, if it does not yet, and passes connections to server until ctx
// ends.
func (d *Door) Open(ctx context.Context, server string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ln != nil {
		return nil
	}
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "http" || u.Port() == "" {
		return fmt.Errorf("the server's address %q is not http://host:port", server)
	}
	// A directory of its own, so that a second Caddy (deploy/edge-handover) can
	// have the socket without the first one's admin endpoint.
	if err := os.MkdirAll(filepath.Dir(d.Path), 0o700); err != nil {
		return err
	}
	// Left by an agent that was killed.
	if err := os.Remove(d.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", d.Path)
	if err != nil {
		return err
	}
	if err := os.Chmod(d.Path, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	d.ln = ln
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	go d.serve(ctx, ln, u.Host)
	return nil
}

func (d *Door) serve(ctx context.Context, ln net.Listener, server string) {
	for {
		c, err := ln.Accept()
		if ctx.Err() != nil {
			return
		}
		if err != nil { // out of file descriptors, say
			d.Log.Warn("the dashboard's socket", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		go pass(ctx, c.(*net.UnixConn), server)
	}
}

// pass copies both ways; an end that is done sending is told to the other.
func pass(ctx context.Context, from *net.UnixConn, server string) {
	defer func() { _ = from.Close() }()
	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", server)
	if err != nil {
		return // Caddy tries again for a few seconds, then answers 502
	}
	to := c.(*net.TCPConn)
	defer func() { _ = to.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = from.Close(); _ = to.Close() })
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(to, from)
		_ = to.CloseWrite()
	}()
	_, _ = io.Copy(from, to)
	_ = from.CloseWrite()
	<-done
}
