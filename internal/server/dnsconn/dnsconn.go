// Package dnsconn is the server's connection to Cloudflare: made once with a
// token for the base domain, it makes the wildcard record, hands the agent what
// Caddy needs for the wildcard certificate, and makes the records of custom
// domains it can see.
package dnsconn

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/dnsconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

const slot = "cloudflare" // where the connection is stored, sealed

// Errors of a connection.
var (
	ErrNotConnected = errors.New("Cloudflare is not connected: connect it in the dashboard's settings or with `zyphron cloudflare connect`") //nolint:staticcheck // a name
	ErrRefused      = errors.New("not connected")
)

// Secrets keeps sealed secrets (the database).
type Secrets interface {
	PutSecret(ctx context.Context, name string, sealed []byte) error
	Secret(ctx context.Context, name string) ([]byte, error)
}

// Sealer seals secrets at rest (secret.Box).
type Sealer interface {
	Seal(plain []byte) ([]byte, error)
	Open(sealed []byte) ([]byte, error)
}

// Conn is the connection. The zero Host means `zyphron dns set` was never run.
type Conn struct {
	Secrets Secrets
	Box     Sealer
	Base    compile.Base
	// Host is the host's own setting, used while nothing is connected here.
	Host     func() (token string, ok bool)
	Resolver interface {
		LookupHost(ctx context.Context, host string) ([]string, error)
	}
	// CNAME looks a name's CNAME up; nil asks the system's resolver.
	CNAME func(ctx context.Context, host string) (string, error)
	API   string
	HTTP  *http.Client

	mu   sync.Mutex
	read bool
	now  *stored
}

type stored struct {
	Token string `json:"token,omitempty"` // "" once disconnected
	Rev   string `json:"rev"`
	// ID marks the DNS records this server makes. It outlives a disconnect.
	ID string `json:"id,omitempty"`
}

func (c *Conn) load(ctx context.Context) (*stored, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.read {
		return c.now, nil
	}
	if c.Secrets == nil || c.Box == nil {
		return nil, nil
	}
	sealed, err := c.Secrets.Secret(ctx, slot)
	if errors.Is(err, compile.ErrNotFound) {
		c.read = true
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b, err := c.Box.Open(sealed)
	if err != nil {
		return nil, fmt.Errorf("the Cloudflare connection: %w", err)
	}
	var s stored
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("the Cloudflare connection: %w", err)
	}
	c.now, c.read = &s, true
	return c.now, nil
}

func (c *Conn) save(ctx context.Context, s stored) error {
	if c.Secrets == nil || c.Box == nil {
		return errors.New("the server has no master key to seal the token with")
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	sealed, err := c.Box.Seal(b)
	if err != nil {
		return err
	}
	if err := c.Secrets.PutSecret(ctx, slot, sealed); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now, c.read = &s, true
	return nil
}

func (c *Conn) client(token, id string) cloudflare.Client {
	return cloudflare.Client{Token: token, API: c.API, HTTP: c.HTTP, ID: id, Here: c.Here}
}

// Here reports whether r leads to this server: to its address, or to a name under
// its base domain.
func (c *Conn) Here(r cloudflare.Record) bool {
	if r.Type == "CNAME" {
		return c.real() && strings.HasSuffix(strings.ToLower(strings.TrimSuffix(r.Content, ".")), "."+c.Base.Domain)
	}
	ip, err := netip.ParseAddr(r.Content)
	return err == nil && slices.Contains(c.Base.PublicIPs(), ip.Unmap())
}

// Aliased reports whether host is a CNAME to a name under the base domain.
func (c *Conn) Aliased(ctx context.Context, host string) bool {
	look := c.CNAME
	if look == nil {
		look = net.DefaultResolver.LookupCNAME
	}
	to, err := look(ctx, host)
	return err == nil && c.Here(cloudflare.Record{Type: "CNAME", Content: to})
}

// Client returns Cloudflare with the connection's token, or ErrNotConnected.
func (c *Conn) Client(ctx context.Context) (cloudflare.Client, error) {
	s, err := c.load(ctx)
	if err != nil {
		return cloudflare.Client{}, err
	}
	if s != nil && s.Token != "" {
		return c.client(s.Token, s.ID), nil
	}
	if s == nil && c.Host != nil {
		if tok, ok := c.Host(); ok {
			// Two servers may have been given the same token.
			sum := sha256.Sum256([]byte(tok + c.wanted()))
			return c.client(tok, hex.EncodeToString(sum[:4])), nil
		}
	}
	return cloudflare.Client{}, ErrNotConnected
}

// Plan is what the node plan says of the connection: nil when there never was one.
func (c *Conn) Plan(ctx context.Context) (*plan.DNS, error) {
	s, err := c.load(ctx)
	switch {
	case err != nil:
		return nil, err
	case s == nil:
		return nil, nil
	case s.Token == "":
		return &plan.DNS{Rev: s.Rev}, nil
	}
	return &plan.DNS{Domain: c.Base.Domain, Rev: s.Rev}, nil
}

// ForAgent is the provider with its secret, for the agent only.
func (c *Conn) ForAgent(ctx context.Context) (dnsconf.Secret, error) {
	s, err := c.load(ctx)
	if err != nil {
		return dnsconf.Secret{}, err
	}
	if s == nil || s.Token == "" {
		return dnsconf.Secret{}, ErrNotConnected
	}
	return dnsconf.Secret{Settings: dnsconf.Settings{Domain: c.Base.Domain, Provider: proxy.DNSProvider{Name: "cloudflare"}, Rev: s.Rev},
		Secret: s.Token}, nil
}

// Addresses are the records that point name at this server.
func (c *Conn) Addresses() []cloudflare.Record {
	var out []cloudflare.Record
	for _, ip := range c.Base.PublicIPs() {
		t := "AAAA"
		if ip = ip.Unmap(); ip.Is4() {
			t = "A"
		}
		out = append(out, cloudflare.Record{Type: t, Content: ip.String()})
	}
	return out
}

// tokenRe is what Caddy's Cloudflare module accepts.
var tokenRe = regexp.MustCompile(`^([A-Za-z0-9_-]{35,50}|cf(ut|at)_[A-Za-z0-9_-]{32,256})$`)

func (c *Conn) real() bool {
	return c.Base.Domain != "" && c.Base.Domain != "localhost"
}

// Connect checks the token by making the wildcard record with it, then stores
// it. A wildcard record somebody else made is left alone and refused.
func (c *Conn) Connect(ctx context.Context, token string) error {
	token = strings.TrimSpace(token)
	switch {
	case !c.real():
		return fmt.Errorf("%w: this server has no base domain yet (ZYPHRON_DOMAIN in /etc/zyphron/server.env)", ErrRefused)
	case len(c.Base.PublicIPs()) == 0:
		return fmt.Errorf("%w: this server does not know its public address, so it cannot make a record for it (ZYPHRON_PUBLIC_IP in /etc/zyphron/server.env)", ErrRefused)
	case !tokenRe.MatchString(token):
		return fmt.Errorf("%w: that is not a Cloudflare API token. A global API key does not work here", ErrRefused)
	}
	id := make([]byte, 4)
	_, _ = rand.Read(id)
	now := stored{Token: token, ID: hex.EncodeToString(id)}
	if before, err := c.load(ctx); err != nil {
		return err
	} else if before != nil && before.ID != "" {
		now.ID = before.ID
	}
	cf := c.client(token, now.ID)
	if _, err := cf.Zone(ctx, c.Base.Domain); err != nil {
		if errors.Is(err, cloudflare.ErrNoRecord) {
			return fmt.Errorf("%w: this token cannot see %s. Give it the permission Zone, DNS, Edit for that zone", ErrRefused, c.Base.Domain)
		}
		return fmt.Errorf("%w: %v", ErrRefused, err)
	}
	made, err := cf.Ensure(ctx, "*."+c.Base.Domain, c.Addresses())
	if errors.Is(err, cloudflare.ErrTaken) {
		return fmt.Errorf("%w: %v, not this server (%s). Zyphron does not change a record it did not make: change or remove it in Cloudflare, then connect again",
			ErrRefused, err, c.wanted())
	}
	if err == nil && !made {
		err = cf.CanEdit(ctx, "*."+c.Base.Domain)
	}
	if err != nil {
		return fmt.Errorf("%w: the token may not edit DNS records: %v", ErrRefused, err)
	}
	rev := make([]byte, 6)
	_, _ = rand.Read(rev)
	now.Rev = hex.EncodeToString(rev)
	return c.save(ctx, now)
}

// Disconnect forgets the token. The records stay: sites use them.
func (c *Conn) Disconnect(ctx context.Context) error {
	s, err := c.load(ctx)
	if err != nil {
		return err
	}
	if s == nil || s.Token == "" {
		return ErrNotConnected
	}
	return c.save(ctx, stored{Rev: "off", ID: s.ID})
}

func (c *Conn) wanted() string {
	var out []string
	for _, r := range c.Addresses() {
		out = append(out, r.String())
	}
	return strings.Join(out, ", ")
}

// Status is the connection as the owner sees it.
type Status struct {
	Connected bool   `json:"connected"`
	Domain    string `json:"domain,omitempty"`
	// OnHost: the token came from `zyphron dns set`, not from here.
	OnHost bool `json:"on_host,omitempty"`
	// Wildcard is where *.<domain> points, and WildcardOK whether that is here.
	Wildcard   string `json:"wildcard,omitempty"`
	WildcardOK bool   `json:"wildcard_ok"`
	// Problem is why Cloudflare cannot be asked now ("" for none).
	Problem string `json:"problem,omitempty"`
}

// Status asks Cloudflare for the wildcard record.
func (c *Conn) Status(ctx context.Context) (Status, error) {
	st := Status{}
	if c.real() {
		st.Domain = c.Base.Domain
	}
	cf, err := c.Client(ctx)
	if errors.Is(err, ErrNotConnected) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.Connected = true
	if s, _ := c.load(ctx); s == nil {
		st.OnHost = true
	}
	if !c.real() {
		return st, nil
	}
	recs, err := cf.Records(ctx, "*."+c.Base.Domain)
	if err != nil {
		st.Problem = err.Error()
		return st, nil
	}
	var at []string
	st.WildcardOK = len(recs) > 0
	for _, r := range recs {
		at = append(at, r.String())
		ip, err := netip.ParseAddr(r.Content)
		if err != nil || !slices.Contains(c.Base.PublicIPs(), ip.Unmap()) {
			st.WildcardOK = false
		}
	}
	st.Wildcard = strings.Join(at, ", ")
	return st, nil
}

// InUse says what outside Zyphron already answers at host, a name under the base
// domain: "" for nothing.
func (c *Conn) InUse(ctx context.Context, host string) (string, error) {
	if !c.real() {
		return "", nil
	}
	if cf, err := c.Client(ctx); err == nil {
		recs, err := cf.Records(ctx, host)
		if err != nil && !errors.Is(err, cloudflare.ErrNoRecord) {
			return "", err
		}
		if err == nil {
			for _, r := range recs {
				if !cf.Ours(r) {
					return "it has its own DNS record, " + r.String(), nil
				}
			}
			return "", nil
		}
	} else if !errors.Is(err, ErrNotConnected) {
		return "", err
	}
	// Without Cloudflare: a name that resolves otherwise than any name would
	// under the wildcard record has a record of its own.
	r := c.Resolver
	if r == nil {
		r = net.DefaultResolver
	}
	at, err := r.LookupHost(ctx, host)
	if err != nil || len(at) == 0 {
		return "", nil //nolint:nilerr // no answer: nothing is there
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	wild, _ := r.LookupHost(ctx, "zy-"+hex.EncodeToString(b)+"."+c.Base.Domain)
	slices.Sort(at)
	slices.Sort(wild)
	here := !slices.ContainsFunc(at, func(a string) bool {
		ip, err := netip.ParseAddr(a)
		return err != nil || !slices.Contains(c.Base.PublicIPs(), ip.Unmap())
	})
	if here || slices.Equal(at, wild) {
		return "", nil
	}
	return "it already leads to " + strings.Join(at, ", "), nil
}
