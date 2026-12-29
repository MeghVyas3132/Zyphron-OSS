// Package cloudflare makes and removes DNS records, turns Cloudflare's proxy on
// or off for them, and knows Cloudflare's address ranges.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultAPI is Cloudflare's API base URL.
const DefaultAPI = "https://api.cloudflare.com/client/v4"

// ErrNoRecord means Cloudflare holds no zone or no A, AAAA or CNAME record for
// a name (its DNS is elsewhere, or it is covered by a wildcard record).
var ErrNoRecord = errors.New("no Cloudflare DNS record")

// ErrTaken means a name has a record that points somewhere else.
var ErrTaken = errors.New("the name has another DNS record")

// madeBy marks the records Zyphron made. It changes and removes no others.
const madeBy = "Made by Zyphron"

// Record is an A, AAAA or CNAME record.
type Record struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment"`
	TTL     int    `json:"ttl"`
}

// Ours reports whether this Zyphron made the record. Another server's in the same
// zone is not. One without an id, from before there were any, is this server's if
// it leads here.
func (c Client) Ours(r Record) bool {
	return r.Comment == c.comment() || r.Comment == madeBy && (c.Here == nil || c.Here(r))
}

func (c Client) comment() string { return strings.TrimSpace(madeBy + " " + c.ID) }

func (r Record) address() bool { return r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME" }

func (r Record) String() string { return r.Type + " " + r.Content }

// Client calls Cloudflare's API with a token that may edit DNS records.
type Client struct {
	Token string
	API   string       // "" means DefaultAPI
	HTTP  *http.Client // nil means a client with a 30 s timeout
	ID    string       // tells this server's records from another Zyphron's
	// Here reports whether a record leads to this server.
	Here func(Record) bool
}

// Zone returns the closest zone the token can see that holds name.
func (c Client) Zone(ctx context.Context, name string) (string, error) {
	_, zone, err := c.zoneOf(ctx, clean(name))
	return zone, err
}

// Records returns the A, AAAA and CNAME records named exactly name. A name in
// no zone the token can see is ErrNoRecord; one without records is not an error.
func (c Client) Records(ctx context.Context, name string) ([]Record, error) {
	zone, _, err := c.zoneOf(ctx, clean(name))
	if err != nil {
		return nil, err
	}
	return c.records(ctx, zone, clean(name))
}

func (c Client) records(ctx context.Context, zone, name string) ([]Record, error) {
	var all, out []Record
	if err := c.do(ctx, "GET", "/zones/"+zone+"/dns_records?name="+url.QueryEscape(name), nil, &all); err != nil {
		return nil, err
	}
	for _, r := range all {
		if r.address() {
			out = append(out, r)
		}
	}
	return out, nil
}

// Ensure makes name's records exactly want. It replaces only records Zyphron
// made: any other that differs is ErrTaken, and nothing is changed. made is
// false when they were already right.
func (c Client) Ensure(ctx context.Context, name string, want []Record) (made bool, err error) {
	name = clean(name)
	zone, _, err := c.zoneOf(ctx, name)
	if err != nil {
		return false, err
	}
	have, err := c.records(ctx, zone, name)
	if err != nil {
		return false, err
	}
	left := append([]Record(nil), want...)
	var old []Record
	for _, h := range have {
		i := -1
		for j, w := range left {
			if h.Type == w.Type && strings.EqualFold(strings.TrimSuffix(h.Content, "."), strings.TrimSuffix(w.Content, ".")) {
				i = j
				break
			}
		}
		switch {
		case i >= 0:
			left = append(left[:i], left[i+1:]...)
		case c.Ours(h):
			old = append(old, h)
		default:
			return false, fmt.Errorf("%w: %s is %s", ErrTaken, name, h)
		}
	}
	// Cloudflare refuses a CNAME next to an address, so the old ones go first.
	for _, h := range old {
		if err := c.do(ctx, "DELETE", "/zones/"+zone+"/dns_records/"+h.ID, nil, nil); err != nil {
			return false, fmt.Errorf("remove %s %s: %w", name, h, err)
		}
	}
	for _, w := range left {
		w.ID, w.Name, w.Comment, w.TTL = "", name, c.comment(), 1 // 1: automatic
		if err := c.do(ctx, "POST", "/zones/"+zone+"/dns_records", w, nil); err != nil {
			return false, fmt.Errorf("create %s %s: %w", name, w, err)
		}
	}
	return len(old)+len(left) > 0, nil
}

// CanEdit checks that the token may write zone's records, by sending a record
// unchanged. A zone without any address record cannot be checked this way.
func (c Client) CanEdit(ctx context.Context, name string) error {
	zone, _, err := c.zoneOf(ctx, clean(name))
	if err != nil {
		return err
	}
	have, err := c.records(ctx, zone, clean(name))
	if err != nil || len(have) == 0 {
		return err
	}
	return c.do(ctx, "PATCH", "/zones/"+zone+"/dns_records/"+have[0].ID, map[string]any{"content": have[0].Content}, nil)
}

// RemoveOurs removes the records of name that Zyphron made.
func (c Client) RemoveOurs(ctx context.Context, name string) error {
	name = clean(name)
	zone, _, err := c.zoneOf(ctx, name)
	if errors.Is(err, ErrNoRecord) {
		return nil
	}
	if err != nil {
		return err
	}
	have, err := c.records(ctx, zone, name)
	if err != nil {
		return err
	}
	for _, h := range have {
		if c.Ours(h) {
			if err := c.do(ctx, "DELETE", "/zones/"+zone+"/dns_records/"+h.ID, nil, nil); err != nil {
				return fmt.Errorf("remove %s %s: %w", name, h, err)
			}
		}
	}
	return nil
}

func clean(name string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// SetProxied turns Cloudflare's proxy on or off for every A, AAAA and CNAME
// record named name, in the closest zone the token can see.
func (c Client) SetProxied(ctx context.Context, name string, on bool) error {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	zone, zoneName, err := c.zoneOf(ctx, name)
	if err != nil {
		return err
	}
	var recs []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := c.do(ctx, "GET", "/zones/"+zone+"/dns_records?name="+url.QueryEscape(name), nil, &recs); err != nil {
		return err
	}
	n := 0
	for _, r := range recs {
		if r.Type != "A" && r.Type != "AAAA" && r.Type != "CNAME" {
			continue
		}
		if err := c.do(ctx, "PATCH", "/zones/"+zone+"/dns_records/"+r.ID, map[string]bool{"proxied": on}, nil); err != nil {
			return fmt.Errorf("%s %s: %w", r.Type, name, err)
		}
		n++
	}
	if n == 0 {
		return fmt.Errorf("%w: zone %s has no A, AAAA or CNAME record named %s", ErrNoRecord, zoneName, name)
	}
	return nil
}

// zoneOf finds the zone holding name: name itself or its closest parent.
func (c Client) zoneOf(ctx context.Context, name string) (id, zone string, err error) {
	for cand := name; strings.Contains(cand, "."); cand = cand[strings.Index(cand, ".")+1:] {
		var zs []struct {
			ID string `json:"id"`
		}
		if err := c.do(ctx, "GET", "/zones?name="+url.QueryEscape(cand), nil, &zs); err != nil {
			return "", "", err
		}
		if len(zs) > 0 {
			return zs[0].ID, cand, nil
		}
	}
	return "", "", fmt.Errorf("%w: no zone the token can see holds %s", ErrNoRecord, name)
}

func (c Client) do(ctx context.Context, method, path string, body, out any) error {
	api := c.API
	if api == "" {
		api = DefaultAPI
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(api, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var env struct {
		Success bool            `json:"success"`
		Result  json.RawMessage `json:"result"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env); err != nil {
		return fmt.Errorf("cloudflare %s %s: status %d: %w", method, path, resp.StatusCode, err)
	}
	if !env.Success || resp.StatusCode >= 300 {
		msgs := make([]string, 0, len(env.Errors))
		for _, e := range env.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("cloudflare %s: status %d: %s", method, resp.StatusCode, strings.Join(msgs, "; "))
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}
