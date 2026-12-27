package agent

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// Certificate feed kinds (emailed).
const (
	KindCertExpiring = "cert.expiring"
	KindCertExpired  = "cert.expired"
)

// certWarnBefore: Caddy renews 30 days ahead, so a certificate this close to
// its end is one whose renewal keeps failing.
const certWarnBefore = 14 * 24 * time.Hour

// CertChecker reads the certificate Caddy serves for each host (a TLS
// handshake to Caddy itself with the host as SNI) and reports the ones near
// or past their end, once per host per day.
type CertChecker struct {
	Addr string // Caddy's HTTPS address as the agent reaches it, e.g. 127.0.0.1:443
	Now  func() time.Time

	reported map[string]string // host -> day reported
}

// Check returns the events due for hosts.
func (c *CertChecker) Check(ctx context.Context, hosts []string) []release.Event {
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	if c.reported == nil {
		c.reported = map[string]string{}
	}
	day := now.UTC().Format("2006-01-02")
	var out []release.Event
	for _, h := range hosts {
		if c.reported[h] == day {
			continue
		}
		notAfter, ok := c.notAfter(ctx, h)
		if !ok {
			continue // no certificate yet (obtained on the first visit): nothing to say
		}
		left := notAfter.Sub(now)
		var kind, msg string
		switch {
		case left <= 0:
			kind, msg = KindCertExpired, fmt.Sprintf("the certificate for %s expired on %s", h, notAfter.UTC().Format(time.DateOnly))
		case left < certWarnBefore:
			kind, msg = KindCertExpiring, fmt.Sprintf("the certificate for %s expires in %d days (%s) and has not been renewed: check DNS and Caddy's log",
				h, int(left.Hours()/24), notAfter.UTC().Format(time.DateOnly))
		default:
			continue
		}
		c.reported[h] = day
		out = append(out, release.Event{ID: fmt.Sprintf("cert-%s-%s", h, day), Service: "host", Kind: kind, Subject: h, Message: msg, At: now.UTC()})
	}
	return out
}

func (c *CertChecker) notAfter(ctx context.Context, host string) (time.Time, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	d := tls.Dialer{NetDialer: &net.Dialer{}, Config: &tls.Config{ServerName: host, InsecureSkipVerify: true}} //nolint:gosec // reads the expiry, trusts nothing
	conn, err := d.DialContext(ctx, "tcp", c.Addr)
	if err != nil {
		return time.Time{}, false
	}
	defer func() { _ = conn.Close() }()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return time.Time{}, false
	}
	return certs[0].NotAfter, true
}
