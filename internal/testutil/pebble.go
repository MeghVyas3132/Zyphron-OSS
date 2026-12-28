//go:build integration

package testutil

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// PebbleImage is Let's Encrypt's test ACME server.
const PebbleImage = "ghcr.io/letsencrypt/pebble:2.8.0"

// PebbleFiles writes a self-signed certificate for Pebble's own HTTPS (the
// ACME directory, named host) and Pebble's config into a directory that
// Pebble and Caddy both mount at /certs; Caddy trusts /certs/cert.pem.
func PebbleFiles(t testing.TB, host string, more ...string) string {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, DNSNames: append([]string{host}, more...),
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"cert.pem": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"key.pem":  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}),
		"pebble.json": []byte(`{"pebble":{"listenAddress":"0.0.0.0:14000","managementListenAddress":"0.0.0.0:15000",` +
			`"certificate":"/certs/cert.pem","privateKey":"/certs/key.pem","httpPort":80,"tlsPort":443,` +
			`"externalAccountBindingRequired":false}}`),
	}
	for name, b := range files {
		// Readable by the containers' users; a throwaway test key.
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil { //nolint:gosec // test files the containers read
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // containers read it
		t.Fatal(err)
	}
	return dir
}

// StartPebble runs Pebble named name on network, validating every challenge
// (PEBBLE_VA_ALWAYS_VALID), and returns its directory URL and the certs
// directory Caddy must mount at /certs. Removed when the test ends.
func StartPebble(t testing.TB, ctx context.Context, rt *runtime.Docker, network, name string) (directory, certs string) {
	t.Helper()
	certs = PebbleFiles(t, name)
	return RunPebble(t, ctx, rt, network, name, certs, ""), certs
}

// RunPebble runs Pebble with the files of PebbleFiles. With a DNS server (an
// address), it checks every challenge there and grants nothing unproven.
func RunPebble(t testing.TB, ctx context.Context, rt *runtime.Docker, network, name, certs, dns string) (directory string) { //nolint:revive // t first
	t.Helper()
	c := plan.Container{Service: "pebble", Name: name, Image: PebbleImage, Networks: []string{network},
		Command: []string{"-config", "/certs/pebble.json"},
		Env:     map[string]string{"PEBBLE_VA_ALWAYS_VALID": "1", "PEBBLE_VA_NOSLEEP": "1", "PEBBLE_WFE_NONCEREJECT": "0"},
		Volumes: []plan.Mount{{Source: certs, Target: "/certs", ReadOnly: true}}}
	if dns != "" {
		c.Command = append(c.Command, "-dnsserver", dns)
		delete(c.Env, "PEBBLE_VA_ALWAYS_VALID")
	}
	if err := rt.Pull(ctx, c.Image); err != nil {
		t.Fatal(err)
	}
	id, err := rt.Create(ctx, c, map[string]string{"zyphron.test": "pebble"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
	if err := rt.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	return "https://" + name + ":14000/dir"
}
