// Package cloudflare turns Cloudflare's proxy on or off for a project's DNS
// records and knows Cloudflare's address ranges.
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

// Client calls Cloudflare's API with a token that may edit DNS records.
type Client struct {
	Token string
	API   string       // "" means DefaultAPI
	HTTP  *http.Client // nil means a client with a 30 s timeout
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
