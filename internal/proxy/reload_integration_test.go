//go:build integration

package proxy

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Visitors that are connected but have not sent their request yet, as during a
// TLS handshake over the internet, get their answer when a deploy reloads
// Caddy. Stock Caddy closes them, so this needs Zyphron's build:
// ZYPHRON_CADDY_IMAGE names it.
func TestCaddyReloadKeepsNewConnections(t *testing.T) {
	image := os.Getenv("ZYPHRON_CADDY_IMAGE")
	if image == "" {
		t.Skip("set ZYPHRON_CADDY_IMAGE to an image built from deploy/caddy")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	adminPort, httpPort := freePort(t), freePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	run(t, ctx, rt, plan.Container{Service: "caddy-reload", Name: "zy-it-reload-" + time.Now().Format("150405"), Image: image,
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
