// Package cftest is a stand-in for Cloudflare's DNS API, for tests.
package cftest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
)

// API holds zones and their records for one token.
type API struct {
	URL string

	mu      sync.Mutex
	token   string
	zones   []string
	records map[string][]cloudflare.Record // by zone
	refuse  string
	n       int
}

// New starts the API; it stops with the test.
func New(t *testing.T, token string, zones ...string) *API {
	a := Handler(token, zones...)
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	a.URL = srv.URL
	return a
}

// Handler is the API without a server around it.
func Handler(token string, zones ...string) *API {
	return &API{token: token, zones: zones, records: map[string][]cloudflare.Record{}}
}

// Put adds a record as somebody other than Zyphron would.
func (a *API) Put(zone string, r cloudflare.Record) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.add(zone, r)
}

// Refuse makes every write fail with why, "" to stop.
func (a *API) Refuse(why string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = why
}

// At is where name points: its records, "" for none.
func (a *API) At(name string) string {
	var out []string
	for _, r := range a.Named(name) {
		out = append(out, r.String())
	}
	return strings.Join(out, ", ")
}

// Proxied reports whether name has records and all are proxied.
func (a *API) Proxied(name string) bool {
	rs := a.Named(name)
	return len(rs) > 0 && !slices.ContainsFunc(rs, func(r cloudflare.Record) bool { return !r.Proxied })
}

// Named lists the records of name.
func (a *API) Named(name string) []cloudflare.Record {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []cloudflare.Record
	for _, rs := range a.records {
		for _, r := range rs {
			if r.Name == name {
				out = append(out, r)
			}
		}
	}
	return out
}

func (a *API) add(zone string, r cloudflare.Record) cloudflare.Record {
	a.n++
	r.ID = "r" + strconv.Itoa(a.n)
	a.records[zone] = append(a.records[zone], r)
	return r
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fail := func(code int, why string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]string{{"message": why}}})
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v}) }
	if r.Header.Get("Authorization") != "Bearer "+a.token {
		fail(http.StatusForbidden, "Invalid access token")
		return
	}
	if r.Method != http.MethodGet && a.refuse != "" {
		fail(http.StatusForbidden, a.refuse)
		return
	}
	name := strings.TrimSuffix(r.URL.Query().Get("name"), ".")
	if r.URL.Path == "/zones" {
		out := []map[string]string{}
		if slices.Contains(a.zones, name) {
			out = append(out, map[string]string{"id": name, "name": name})
		}
		reply(out)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // zones/<zone>/dns_records[/<id>]
	if len(parts) < 3 || !slices.Contains(a.zones, parts[1]) {
		fail(http.StatusNotFound, "not found")
		return
	}
	zone := parts[1]
	at := -1
	if len(parts) == 4 {
		at = slices.IndexFunc(a.records[zone], func(x cloudflare.Record) bool { return x.ID == parts[3] })
		if at < 0 {
			fail(http.StatusNotFound, "Record does not exist.")
			return
		}
	}
	switch r.Method {
	case http.MethodGet:
		out := []cloudflare.Record{}
		for _, x := range a.records[zone] {
			if t := r.URL.Query().Get("type"); x.Name == name && (t == "" || t == x.Type) {
				out = append(out, x)
			}
		}
		reply(out)
	case http.MethodPost:
		var x cloudflare.Record
		if err := json.NewDecoder(r.Body).Decode(&x); err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		// Like Cloudflare, take a name relative to the zone and keep it whole.
		if x.Name = strings.TrimSuffix(x.Name, "."); x.Name != zone && !strings.HasSuffix(x.Name, "."+zone) {
			x.Name += "." + zone
		}
		for _, h := range a.records[zone] {
			if h.Name == x.Name && (h.Type == "CNAME" || x.Type == "CNAME") {
				fail(http.StatusBadRequest, "An A, AAAA, or CNAME record with that host already exists.")
				return
			}
		}
		reply(a.add(zone, x))
	case http.MethodPatch:
		if err := json.NewDecoder(r.Body).Decode(&a.records[zone][at]); err != nil {
			fail(http.StatusBadRequest, err.Error())
			return
		}
		reply(a.records[zone][at])
	case http.MethodDelete:
		a.records[zone] = slices.Delete(a.records[zone], at, at+1)
		reply(map[string]string{"id": parts[3]})
	}
}
