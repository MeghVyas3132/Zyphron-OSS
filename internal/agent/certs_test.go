package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func shortCert(t *testing.T, host string, notAfter time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: notAfter.Add(-90 * 24 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestCertExpiringOnce(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	certs := map[string]tls.Certificate{
		"shop.example.com": shortCert(t, "shop.example.com", now.Add(5*24*time.Hour)),  // expiring
		"blog.example.com": shortCert(t, "blog.example.com", now.Add(60*24*time.Hour)), // fine
		"old.example.com":  shortCert(t, "old.example.com", now.Add(-time.Hour)),       // expired
	}
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		c, ok := certs[h.ServerName]
		if !ok {
			return nil, nil // no certificate: the handshake fails, as Caddy's does for unknown names
		}
		return &c, nil
	}}
	srv.StartTLS()
	defer srv.Close()
	c := &CertChecker{Addr: srv.Listener.Addr().String(), Now: func() time.Time { return now }}
	hosts := []string{"shop.example.com", "blog.example.com", "old.example.com", "new.example.com"}
	evs := c.Check(context.Background(), hosts)
	got := map[string]string{}
	for _, e := range evs {
		got[e.Kind] += e.Message + ";"
	}
	if len(evs) != 2 || !strings.Contains(got[KindCertExpiring], "shop.example.com") || !strings.Contains(got[KindCertExpiring], "5 days") ||
		!strings.Contains(got[KindCertExpired], "old.example.com") {
		t.Fatalf("events %v", got)
	}
	if evs := c.Check(context.Background(), hosts); len(evs) != 0 {
		t.Fatalf("twice the same day: %+v", evs)
	}
	now = now.Add(24 * time.Hour)
	if evs := c.Check(context.Background(), hosts); len(evs) != 2 {
		t.Fatalf("the next day: %+v", evs)
	}
}
