//go:build integration

package proxy

import (
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// Zyphron's Caddy gets the wildcard certificate through Cloudflare's API and an
// authority that checks the DNS record, both stand-ins. A site served before
// Cloudflare is connected keeps its certificate, a token that does not work takes
// nothing down, and with one that does a name nobody visited yet has HTTPS.
func TestCaddyReloadToAWildcardCertificate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	image := os.Getenv("ZYPHRON_CADDY_IMAGE")
	if image == "" {
		t.Skip("set ZYPHRON_CADDY_IMAGE to an image built from deploy/caddy")
	}
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	const good = "cf-token-0123456789-0123456789-012345"
	const zone = "zyphron.example"
	suffix := time.Now().Format("150405")
	network := "zyphron-wild-it-" + suffix
	if err := rt.EnsureNetwork(ctx, network); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), network) })

	pebble := "zy-it-wild-pebble-" + suffix
	certs := testutil.PebbleFiles(t, pebble, "api.cloudflare.com")
	bin := filepath.Join(certs, "fakecloudflare")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "../testutil/fakecloudflare")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+goruntime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	fake, caddy := "zy-it-wild-cf-"+suffix, "zy-it-wild-caddy-"+suffix
	run(t, ctx, rt, plan.Container{Service: "cf", Name: fake, Image: "alpine:3.22", Networks: []string{network},
		Command: []string{"/certs/fakecloudflare", good, zone, caddy}, Volumes: []plan.Mount{{Source: certs, Target: "/certs", ReadOnly: true}}})
	ip, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", fake).Output()
	if err != nil {
		t.Fatal(err)
	}
	dns := strings.TrimSpace(string(ip))
	directory := testutil.RunPebble(t, ctx, rt, network, pebble, certs, dns+":53")
	if err := os.WriteFile(filepath.Join(certs, "resolv.conf"), []byte("nameserver "+dns+"\n"), 0o644); err != nil { //nolint:gosec // the container reads it
		t.Fatal(err)
	}

	secrets := t.TempDir()
	adminPort, httpsPort := freePort(t), freePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	run(t, ctx, rt, plan.Container{Service: "caddy", Name: caddy, Image: image, Networks: []string{network},
		Env:     map[string]string{"SSL_CERT_FILE": "/certs/cert.pem"},
		Command: []string{"sh", "-c", `echo '{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}' > /tmp/boot.json && caddy run --config /tmp/boot.json`},
		Volumes: []plan.Mount{{Source: certs, Target: "/certs", ReadOnly: true}, {Source: secrets, Target: secrets, ReadOnly: true},
			{Source: filepath.Join(certs, "resolv.conf"), Target: "/etc/resolv.conf", ReadOnly: true}},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: httpsPort, Container: 443}}})
	c := Client{Admin: "http://" + origin}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if _, err := c.Current(ctx); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("caddy admin never came up: %v", err)
		}
	}
	a := Applier{Client: c, UpstreamAddr: func(string, int) string { return "127.0.0.1:1" },
		Options: Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80, HTTPSPort: 443, AutoHTTPS: true,
			ACME: ACME{CA: directory, Email: "ops@zyphron.example", TrustedRoots: []string{"/certs/cert.pem"}}}}
	serve := func(hosts ...string) {
		t.Helper()
		var rs []plan.Route
		for _, h := range hosts {
			rs = append(rs, plan.Route{Hosts: []string{h + "." + zone}, Upstreams: []plan.Upstream{{Service: "none", Port: 1, Weight: 1}}})
		}
		if err := a.Apply(ctx, rs); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(token string) {
		t.Helper()
		file := filepath.Join(secrets, "dns-"+token[:4])
		if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
			t.Fatal(err)
		}
		a.SetWildcard(&Wildcard{Domain: zone, DNS: DNSProvider{Name: "cloudflare"}, SecretFile: file})
	}
	cert := func(label string, within time.Duration, ok func(*x509.Certificate) bool) *x509.Certificate {
		t.Helper()
		for deadline := time.Now().Add(within); ; time.Sleep(500 * time.Millisecond) {
			got, err := handshake(fmt.Sprintf("127.0.0.1:%d", httpsPort), strings.TrimPrefix(label+"."+zone, "."))
			if err == nil && ok(got) {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: no such certificate in %s: %v\n%s\n%s", label, within, err, containerLogs(t, caddy), containerLogs(t, fake))
			}
		}
	}
	named := func(n string) func(*x509.Certificate) bool {
		return func(c *x509.Certificate) bool { return slices.Contains(c.DNSNames, n) }
	}

	serve("old")
	before := cert("old", 60*time.Second, named("old."+zone))

	connect("wrong-0123456789-0123456789-0123456789")
	serve("old", "new")
	if now := cert("old", 5*time.Second, named("old."+zone)); now.SerialNumber.Cmp(before.SerialNumber) != 0 {
		t.Error("connecting took the site's certificate away")
	}
	cert("new", 60*time.Second, named("new."+zone))

	connect(good)
	serve("old", "new")
	cert("", 3*time.Minute, named(zone)) // the domain itself comes with it
	cert("anything", 2*time.Minute, named("*."+zone))
	serve("old", "new", "later")
	cert("later", 5*time.Second, named("*."+zone))
	cert("old", 5*time.Second, func(*x509.Certificate) bool { return true })
}
