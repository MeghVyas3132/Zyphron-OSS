package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
)

// dnsRetry is how long a failed change of the DNS provider waits.
const dnsRetry = time.Minute

// dnsSync moves Caddy to the DNS provider the plan names. A provider Caddy
// refuses never holds up the routes: Caddy goes on with the one before.
type dnsSync struct {
	keeper *dnsconf.Keeper
	proxy  wildcarder
	client func() (Client, bool)
	log    *slog.Logger

	inUse, next *proxy.Wildcard
	trying      bool
	retryAt     time.Time
	refused     bool
	err         error // why the provider is not in use, for the status
}

// sync reports whether Caddy needs a new configuration.
func (d *dnsSync) sync(ctx context.Context, want *plan.DNS) bool {
	if d.keeper == nil || d.proxy == nil || time.Now().Before(d.retryAt) {
		return false
	}
	w, changed, err := d.keeper.Sync(ctx, want, func(ctx context.Context) (dnsconf.Secret, error) {
		c, ok := d.client()
		if !ok {
			return dnsconf.Secret{}, errors.New("no agent token yet")
		}
		return c.FetchDNS(ctx)
	})
	if err != nil {
		d.fail(err)
		if !changed {
			return false
		}
	}
	if !changed && !d.refused {
		d.err = nil
		return false
	}
	d.next, d.trying = w, true
	d.proxy.SetWildcard(w)
	return true
}

// apply loads the configuration; when Caddy refuses it with a new provider, it
// loads it with the one before.
func (d *dnsSync) apply(load func() error) error {
	err := load()
	if !d.trying {
		return err
	}
	d.trying = false
	if err == nil {
		d.inUse, d.err, d.refused = d.next, nil, false
		if err := d.keeper.Clean(); err != nil {
			d.log.Warn("remove old DNS secrets", "err", err)
		}
		return nil
	}
	d.proxy.SetWildcard(d.inUse)
	if err2 := load(); err2 != nil {
		d.next, d.trying = nil, false
		d.refused, d.retryAt = true, time.Time{} // Caddy itself is the problem: try again with the next apply
		return err2
	}
	d.refused = true
	d.fail(fmt.Errorf("Caddy refused the DNS provider: %w", err)) //nolint:staticcheck // a name
	return nil
}

func (d *dnsSync) fail(err error) {
	d.err, d.retryAt = err, time.Now().Add(dnsRetry)
	d.log.Error("DNS provider", "err", err)
}

// FetchDNS asks the server for the DNS provider's settings and secret.
func (c Client) FetchDNS(ctx context.Context) (dnsconf.Secret, error) {
	var s dnsconf.Secret
	resp, err := c.do(ctx, http.MethodGet, "/v1/agent/dns", nil, 10*time.Second)
	if err != nil {
		return s, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return s, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return s, json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&s)
}
