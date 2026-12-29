//go:build integration

package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// ourCaddy runs Zyphron's Caddy build with an empty configuration.
func ourCaddy(t *testing.T, ctx context.Context, service string, vols ...plan.Mount) (c Client, origin string, httpPort int) { //nolint:revive // t first
	t.Helper()
	image := os.Getenv("ZYPHRON_CADDY_IMAGE")
	if image == "" {
		t.Skip("set ZYPHRON_CADDY_IMAGE to an image built from deploy/caddy")
	}
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	adminPort := freePort(t)
	httpPort = freePort(t)
	origin = fmt.Sprintf("127.0.0.1:%d", adminPort)
	run(t, ctx, rt, plan.Container{Service: service, Name: "zy-it-" + service + "-" + time.Now().Format("150405"), Image: image, Volumes: vols,
		Command: []string{"sh", "-c", `echo '{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}' > /tmp/boot.json && caddy run --config /tmp/boot.json`},
		Ports:   []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: httpPort, Container: 80}}})
	c = Client{Admin: "http://" + origin}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if _, err := c.Current(ctx); err == nil {
			return c, origin, httpPort
		} else if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
	}
}

// Visitors that are connected but have not sent their request yet, as during a
// TLS handshake over the internet, get their answer when a deploy reloads
// Caddy. Stock Caddy closes them, so this needs Zyphron's build:
// ZYPHRON_CADDY_IMAGE names it.
func TestCaddyReloadKeepsNewConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, origin, httpPort := ourCaddy(t, ctx, "caddy-reload")
	a := Applier{Client: c, UpstreamAddr: func(string, int) string { return "127.0.0.1:1" },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80}}
	load := func(host string) {
		t.Helper()
		if err := a.Apply(ctx, []plan.Route{{Hosts: []string{host}, Upstreams: []plan.Upstream{{Service: "none", Port: 1, Weight: 1}}}}); err != nil {
			t.Fatal(err)
		}
	}
	load("one.test")
	var conns []net.Conn
	for range 20 {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", httpPort))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		conns = append(conns, conn)
	}
	time.Sleep(300 * time.Millisecond) // accepted by the first configuration
	load("two.test")
	time.Sleep(500 * time.Millisecond)
	lost := 0
	for _, conn := range conns {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, err := fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: unknown.test\r\n\r\n")
		var resp *http.Response
		if err == nil {
			resp, err = http.ReadResponse(bufio.NewReader(conn), nil)
		}
		if err != nil {
			lost++
			t.Log(err)
			continue
		}
		_ = resp.Body.Close()
	}
	if lost > 0 {
		t.Fatalf("%d of %d connections were closed without an answer", lost, len(conns))
	}
}

// A deploy of one app reloads Caddy; the websockets of another stay open.
func TestCaddyReloadKeepsWebsockets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405")
	netName, web := "zyphron-ws-it-"+suffix, "zy-ws-web-"+suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })
	run(t, ctx, rt, plan.Container{Service: web, Name: web, Image: "traefik/whoami:v1.10", Networks: []string{netName}})
	adminPort, httpPort := freePort(t), freePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	run(t, ctx, rt, plan.Container{Service: "caddy-ws", Name: "zy-ws-caddy-" + suffix, Image: "caddy:2.11-alpine", Networks: []string{netName},
		Command: []string{"sh", "-c", `echo '{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}' > /tmp/boot.json && caddy run --config /tmp/boot.json`},
		Ports:   []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: httpPort, Container: 80}}})
	c := Client{Admin: "http://" + origin}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if _, err := c.Current(ctx); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
	}
	a := Applier{Client: c, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80}}
	routes := []plan.Route{{Hosts: []string{"ws.test"}, Upstreams: []plan.Upstream{{Service: web, Port: 80, Weight: 1}}}}
	if err := a.Apply(ctx, routes); err != nil {
		t.Fatal(err)
	}
	waitServing(t, fmt.Sprintf("http://127.0.0.1:%d/", httpPort), "ws.test")

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", httpPort))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	r := bufio.NewReader(conn)
	if _, err := fmt.Fprint(conn, "GET /echo HTTP/1.1\r\nHost: ws.test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("no websocket: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	echo := func(when string) {
		t.Helper()
		// "hi" as a masked text frame, the mask all zeros; it comes back unmasked.
		if _, err := conn.Write([]byte{0x81, 0x82, 0, 0, 0, 0, 'h', 'i'}); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		got := make([]byte, 4)
		if _, err := io.ReadFull(r, got); err != nil || string(got) != "\x81\x02hi" {
			t.Fatalf("%s: %q %v", when, got, err)
		}
	}
	echo("before the reload")
	routes = append(routes, plan.Route{Hosts: []string{"other.test"}, Upstreams: []plan.Upstream{{Service: web, Port: 80, Weight: 1}}})
	if err := a.Apply(ctx, routes); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second) // the old configuration is shut down beside the new one
	echo("after it")
}

// Every DNS provider's module takes its secret from a file, so connecting a
// provider or changing its token is a reload; a token that is not one is
// refused, and the configuration before it stays.
func TestCaddyReloadTakesDNSSecretFromAFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := t.TempDir()
	c, origin, _ := ourCaddy(t, ctx, "caddy-dns", plan.Mount{Source: dir, Target: dir, ReadOnly: true})
	a := Applier{Client: c, UpstreamAddr: func(string, int) string { return "127.0.0.1:1" },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80, HTTPSPort: 443, AutoHTTPS: true}}
	config := map[string]map[string]string{"route53": {"access_key_id": "AKIAEXAMPLE", "region": "eu-west-1"}, "namecheap": {"user": "someone", "client_ip": "203.0.113.7"}}
	load := func(name, token string) error {
		file := filepath.Join(dir, "dns-"+name)
		if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		a.SetWildcard(&Wildcard{Domain: "zyphron.example", DNS: DNSProvider{Name: name, Config: config[name]}, SecretFile: file})
		return a.Apply(ctx, []plan.Route{{Hosts: []string{"shop.zyphron.example"}, Upstreams: []plan.Upstream{{Service: "none", Port: 1, Weight: 1}}}})
	}
	for _, name := range Providers() {
		if err := load(name, "abcdefghij0123456789abcdefghij0123456789"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := load("cloudflare", "short"); err == nil {
		t.Error("Caddy took a token that is not one: the file is not read")
	}
}
