//go:build integration

package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// handshake connects with SNI name and returns the certificate Caddy served.
func handshake(addr, name string) (*x509.Certificate, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: name, InsecureSkipVerify: true}) //nolint:gosec // issued by Pebble
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState().PeerCertificates[0], nil
}

// A served host gets a certificate from the ACME CA at its first handshake;
// a host Zyphron does not serve gets none (and no order is placed for it).
func TestCaddyGetsCertificateFromPebble(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	suffix := time.Now().Format("150405")
	netName := "zyphron-tls-it-" + suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })

	directory, certs := testutil.StartPebble(t, ctx, rt, netName, "zy-it-pebble-"+suffix)
	app := "zy-it-tls-app-" + suffix
	run(t, ctx, rt, plan.Container{Service: "app", Name: app, Image: "traefik/whoami:v1.10", Networks: []string{netName}})

	adminPort, httpPort, httpsPort, askPort := freePort(t), freePort(t), freePort(t), freePort(t)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["127.0.0.1:` + fmt.Sprint(adminPort) + `"]}}`
	run(t, ctx, rt, plan.Container{Service: "caddy", Name: "zy-it-tls-caddy-" + suffix, Image: "caddy:2.11-alpine",
		Networks: []string{netName},
		Command:  []string{"sh", "-c", "echo '" + boot + "' > /tmp/boot.json && caddy run --config /tmp/boot.json"},
		Volumes:  []plan.Mount{{Source: certs, Target: "/certs", ReadOnly: true}},
		Ports: []plan.Port{
			{HostIP: "127.0.0.1", Host: adminPort, Container: 2019},
			{HostIP: "127.0.0.1", Host: httpPort, Container: 80},
			{HostIP: "127.0.0.1", Host: httpsPort, Container: 443},
			{HostIP: "127.0.0.1", Host: askPort, Container: 7801},
		}})
	c := Client{Admin: fmt.Sprintf("http://127.0.0.1:%d", adminPort)}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := c.Current(ctx); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	a := Applier{Client: c, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{fmt.Sprintf("127.0.0.1:%d", adminPort)},
			HTTPPort: 80, HTTPSPort: 443, AutoHTTPS: true, AskListen: "0.0.0.0:7801",
			ACME: ACME{CA: directory, Email: "ops@e2e.test", TrustedRoots: []string{"/certs/cert.pem"}}}}
	routes := []plan.Route{{Hosts: []string{"shop.e2e.test"}, Upstreams: []plan.Upstream{{Service: app, Port: 80, Weight: 1}}}}
	if err := a.Apply(ctx, routes); err != nil {
		t.Fatal(err)
	}

	ask := func(host string) int {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/ask?domain=%s", askPort, host))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if ask("shop.e2e.test") != 200 || ask("stranger.e2e.test") != 404 {
		t.Fatalf("ask: shop %d, stranger %d", ask("shop.e2e.test"), ask("stranger.e2e.test"))
	}

	httpsAddr := fmt.Sprintf("127.0.0.1:%d", httpsPort)
	var cert *x509.Certificate
	deadline = time.Now().Add(90 * time.Second)
	for {
		if cert, err = handshake(httpsAddr, "shop.e2e.test"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no certificate for a served host: %v\n%s", err, containerLogs(t, "zy-it-tls-caddy-"+suffix))
		}
		time.Sleep(time.Second)
	}
	if !strings.Contains(cert.Issuer.CommonName, "Pebble") || !slices.Contains(cert.DNSNames, "shop.e2e.test") {
		t.Fatalf("certificate issuer %q, names %v", cert.Issuer.CommonName, cert.DNSNames)
	}
	if _, err := handshake(httpsAddr, "stranger.e2e.test"); err == nil {
		t.Fatal("a host Zyphron does not serve got a certificate")
	}

	// The site answers over HTTPS; plain HTTP redirects there.
	tr := &http.Transport{TLSClientConfig: &tls.Config{ServerName: "shop.e2e.test", InsecureSkipVerify: true}} //nolint:gosec // Pebble
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+httpsAddr+"/", nil)
	req.Host = "shop.e2e.test"
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("https GET: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/x", httpPort), nil)
	req.Host = "shop.e2e.test"
	resp, err = noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect || resp.Header.Get("Location") != "https://shop.e2e.test/x" {
		t.Fatalf("http GET: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func containerLogs(t *testing.T, name string) string {
	t.Helper()
	out, _ := exec.Command("docker", "logs", "--tail", "80", name).CombinedOutput()
	return string(out)
}
