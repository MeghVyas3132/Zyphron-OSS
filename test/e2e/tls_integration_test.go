//go:build integration

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cli"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/domains"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// fakeDNS answers the domain checks the way the owner's DNS would.
type fakeDNS struct {
	mu    sync.Mutex
	hosts map[string][]string
}

func (f *fakeDNS) LookupHost(_ context.Context, host string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a, ok := f.hosts[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (f *fakeDNS) LookupCNAME(_ context.Context, host string) (string, error) {
	return host + ".", nil // no CNAME: Go returns the name itself
}

func (f *fakeDNS) point(host string, addrs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts[host] = addrs
}

// tlsHandshake connects with SNI name and returns the certificate served.
func tlsHandshake(addr, name string) (*x509.Certificate, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: name, InsecureSkipVerify: true}) //nolint:gosec // issued by Pebble
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, errors.New("no certificate")
	}
	return certs[0], nil
}

// A custom domain is routed (and gets a certificate) only once its DNS points
// at the server; a name Zyphron does not serve never gets a certificate.
func TestE2EHTTPSCustomDomain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = scope(t) // this test's agent leaves other tests' containers alone
	suffix := time.Now().Format("150405")
	project := "tls" + suffix
	const custom, publicIP = "shop.example.test", "203.0.113.7"
	t.Cleanup(func() {
		obs, _ := rt.List(context.Background())
		for _, o := range obs {
			if strings.HasPrefix(o.Labels[agent.LabelService], project+"-") {
				_ = rt.Remove(context.Background(), o.ID)
			}
		}
	})

	// Server: Postgres, API, the domain poller with a fake resolver.
	pgURL, _ := testutil.StartPostgres(t)
	store, err := db.Open(ctx, pgURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ownerTok, _ := store.CreateToken(ctx, db.KindOwner)
	agentTok, _ := store.CreateToken(ctx, db.KindAgent)
	netName := "zyphron-e2e-tls-" + suffix
	base := compile.Base{Domain: "e2e.test", PublicIP: netip.MustParseAddr(publicIP), Network: netName, DefaultMemoryMB: 64}
	handler, releaser := api.NewServer(api.Config{Store: store, Model: store, Domains: store, Base: base})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	dns := &fakeDNS{hosts: map[string][]string{}}
	poller := &domains.Poller{Store: store, Publish: releaser.Republish,
		Verifier: domains.Verifier{Resolver: dns, PublicIPs: []netip.Addr{base.PublicIP}, Base: base.Domain,
			Cloudflare: func(netip.Addr) bool { return false }},
		Feed: func(ctx context.Context, evs []release.Event) { _, _ = store.RecordEvents(ctx, evs) }}

	// Edge: Pebble as the CA, Caddy with automatic HTTPS.
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })
	directory, certs := testutil.StartPebble(t, ctx, rt, netName, "zy-e2e-pebble-"+suffix)
	logDir := t.TempDir()
	adminPort, httpPort, httpsPort, probePort := testutil.FreePort(t), testutil.FreePort(t), testutil.FreePort(t), testutil.FreePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}`
	caddyName := "zy-e2e-tls-caddy-" + suffix
	caddy := plan.Container{Service: "caddy", Name: caddyName, Image: "caddy:2.11-alpine", Networks: []string{netName},
		Command: []string{"sh", "-c", "echo '" + boot + "' > /tmp/b.json && caddy run --config /tmp/b.json"},
		Volumes: []plan.Mount{{Source: logDir, Target: "/logs"}, {Source: certs, Target: "/certs", ReadOnly: true}},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: httpPort, Container: 80},
			{HostIP: "127.0.0.1", Host: httpsPort, Container: 443}, {HostIP: "127.0.0.1", Host: probePort, Container: 2020}}}
	if err := rt.Pull(ctx, caddy.Image); err != nil {
		t.Fatal(err)
	}
	cid, err := rt.Create(ctx, caddy, map[string]string{"art.zyphron.test": "e2e"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), cid) })
	if err := rt.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}
	admin := proxy.Client{Admin: "http://" + origin}
	waitFor(t, 30*time.Second, "caddy admin", func() bool { _, err := admin.Current(ctx); return err == nil })

	// Agent.
	agentCtx, stopAgent := context.WithCancel(ctx)
	agentDone := make(chan struct{})
	defer func() { stopAgent(); <-agentDone }()
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx, agent.Config{
			ServerURL: srv.URL, Token: agentTok, StatePath: filepath.Join(t.TempDir(), "plan.json"),
			Interval: 2 * time.Second, LongPoll: 5 * time.Second, RetryMin: 200 * time.Millisecond, RetryMax: time.Second,
			Runtime: rt, Probe: proxy.Prober{Addr: fmt.Sprintf("http://127.0.0.1:%d", probePort)},
			AccessLog: filepath.Join(logDir, "access.log"), ReleaseTick: 500 * time.Millisecond,
			Reconcile: agent.Options{HealthTimeout: 30 * time.Second, PollEvery: 200 * time.Millisecond, StopTimeout: 5 * time.Second},
			Proxy: proxy.Applier{Client: admin, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
				Options: proxy.Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80, HTTPSPort: 443,
					AutoHTTPS: true, ACME: proxy.ACME{CA: directory, Email: "ops@e2e.test", TrustedRoots: []string{"/certs/cert.pem"}},
					AccessLog: true, AccessLogFile: "/logs/access.log", ProbeListen: "0.0.0.0:2020"}},
		})
	}()

	zyphron := func(args ...string) string {
		t.Helper()
		root := cli.NewRoot()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(append(args, "--server", srv.URL, "--token", ownerTok))
		if err := root.Execute(); err != nil {
			t.Fatalf("zyphron %s: %v", strings.Join(args, " "), err)
		}
		return out.String()
	}
	httpsAddr := fmt.Sprintf("127.0.0.1:%d", httpsPort)
	get := func(host string) string {
		tr := &http.Transport{TLSClientConfig: &tls.Config{ServerName: host, InsecureSkipVerify: true}} //nolint:gosec // Pebble
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+httpsAddr+"/", nil)
		req.Host = host
		resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return fmt.Sprintf("%d %s", resp.StatusCode, b)
	}

	zyphron("projects", "create", project)
	zyphron("services", "set", project+"/web", "--port", "80")
	zyphron("deploy", project+"/web", "--image", "traefik/whoami:v1.10")
	waitFor(t, 2*time.Minute, "the project serving over HTTPS on the base domain", func() bool {
		return strings.HasPrefix(get(project+".e2e.test"), "200 ")
	})

	// The custom domain stays pending (and unserved) while DNS points elsewhere.
	zyphron("domains", "add", project, custom)
	dns.point(custom, "198.51.100.1")
	if err := poller.CheckAll(ctx); err != nil {
		t.Fatal(err)
	}
	if out := zyphron("domains", "list", project); !strings.Contains(out, "pending") {
		t.Fatalf("before DNS points here:\n%s", out)
	}
	time.Sleep(3 * time.Second) // give a wrongly published route time to reach Caddy
	if _, err := tlsHandshake(httpsAddr, custom); err == nil {
		t.Fatal("an unverified custom domain got a certificate")
	}

	// Pointed at the server: verified, routed, HTTPS with Pebble's certificate.
	dns.point(custom, publicIP)
	if err := poller.CheckAll(ctx); err != nil {
		t.Fatal(err)
	}
	if out := zyphron("domains", "list", project); !strings.Contains(out, "verified") {
		t.Fatalf("after DNS points here:\n%s", out)
	}
	var cert *x509.Certificate
	waitFor(t, 2*time.Minute, "a certificate for the custom domain", func() bool {
		cert, err = tlsHandshake(httpsAddr, custom)
		return err == nil && slices.Contains(cert.DNSNames, custom)
	})
	if !strings.Contains(cert.Issuer.CommonName, "Pebble") {
		t.Fatalf("issuer %q", cert.Issuer.CommonName)
	}
	if got := get(custom); !strings.HasPrefix(got, "200 ") || !strings.Contains(got, "Host: "+custom) {
		t.Fatalf("GET https://%s/: %s", custom, got)
	}

	// A stranger's SNI gets no certificate.
	if _, err := tlsHandshake(httpsAddr, "stranger.example.test"); err == nil {
		t.Fatal("a name Zyphron does not serve got a certificate")
	}
}
