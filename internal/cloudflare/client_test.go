package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
)

type fakeAPI struct {
	mu      sync.Mutex
	records map[string][]map[string]any // zone id -> records
	patched []string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer cf-token" {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":9109,"message":"Invalid access token"}]}`)
		return
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
	switch {
	case r.Method == "GET" && r.URL.Path == "/zones":
		if r.URL.Query().Get("name") == "example.com" {
			reply([]map[string]any{{"id": "z1", "name": "example.com"}})
			return
		}
		reply([]any{})
	case r.Method == "GET" && r.URL.Path == "/zones/z1/dns_records":
		var out []map[string]any
		for _, rec := range f.records["z1"] {
			if rec["name"] == r.URL.Query().Get("name") {
				out = append(out, rec)
			}
		}
		reply(out)
	case r.Method == "PATCH" && strings.HasPrefix(r.URL.Path, "/zones/z1/dns_records/"):
		b, _ := io.ReadAll(r.Body)
		f.patched = append(f.patched, strings.TrimPrefix(r.URL.Path, "/zones/z1/dns_records/")+" "+string(b))
		reply(map[string]any{})
	default:
		http.NotFound(w, r)
	}
}

func newFake(t *testing.T) (*fakeAPI, Client) {
	t.Helper()
	f := &fakeAPI{records: map[string][]map[string]any{"z1": {
		{"id": "r1", "name": "shop.example.com", "type": "A"},
		{"id": "r2", "name": "shop.example.com", "type": "AAAA"},
		{"id": "r3", "name": "shop.example.com", "type": "TXT"},
		{"id": "r4", "name": "other.example.com", "type": "CNAME"},
	}}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, Client{Token: "cf-token", API: srv.URL, HTTP: srv.Client()}
}

func TestSetProxiedPatchesEveryRecordOfName(t *testing.T) {
	f, c := newFake(t)
	if err := c.SetProxied(context.Background(), "shop.example.com", true); err != nil {
		t.Fatal(err)
	}
	if len(f.patched) != 2 || f.patched[0] != `r1 {"proxied":true}` || f.patched[1] != `r2 {"proxied":true}` {
		t.Fatalf("patched %q", f.patched)
	}
}

func TestSetProxiedNoRecordSaysSo(t *testing.T) {
	_, c := newFake(t)
	err := c.SetProxied(context.Background(), "nothing.example.com", false)
	if !errors.Is(err, ErrNoRecord) || !strings.Contains(err.Error(), "nothing.example.com") {
		t.Fatalf("no record: %v", err)
	}
	err = c.SetProxied(context.Background(), "shop.elsewhere.org", false)
	if !errors.Is(err, ErrNoRecord) || !strings.Contains(err.Error(), "elsewhere.org") {
		t.Fatalf("no zone: %v", err)
	}
	c.Token = "wrong"
	if err := c.SetProxied(context.Background(), "shop.example.com", true); err == nil || errors.Is(err, ErrNoRecord) ||
		!strings.Contains(err.Error(), "Invalid access token") {
		t.Fatalf("bad token: %v", err)
	}
}

func TestContainsCloudflareRanges(t *testing.T) {
	for addr, want := range map[string]bool{"104.16.0.1": true, "2606:4700::1": true, "8.8.8.8": false, "::ffff:104.16.0.1": true} {
		if got := Contains(netip.MustParseAddr(addr)); got != want {
			t.Fatalf("Contains(%s) = %v", addr, got)
		}
	}
	if len(Ranges()) != 22 {
		t.Fatalf("%d ranges", len(Ranges()))
	}
}
