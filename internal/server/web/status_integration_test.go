//go:build integration

package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// The page says whether the services answer and nothing else, and only when the
// owner wants it.
func TestStatusPage(t *testing.T) {
	s, ctx := newSite(t), context.Background()
	tok, _ := s.d.CreatePasskeyLink(ctx, time.Minute)
	b, key := s.browser(), newDevice(t, s.url)
	if code, body, _ := b.do("POST", "/passkey/"+tok+"/finish", key.create(t, "localhost", b.challenge("/passkey/"+tok))); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	post := func(path string, v url.Values) {
		t.Helper()
		if code := b.form(path, v); code != http.StatusNoContent {
			t.Fatalf("%s: %d", path, code)
		}
	}
	post("/app/projects", url.Values{"name": {"shop"}})
	post("/app/projects/shop/services", url.Values{"name": {"web"}, "port": {"8080"}})
	post("/app/projects/shop/services", url.Values{"name": {"worker"}})
	r1, err := s.d.CreateRelease(ctx, "shop", "web", "registry.example/secret-name:1", "")
	if err != nil {
		t.Fatal(err)
	}
	record := func(id, service, kind, msg string) {
		t.Helper()
		e := release.Event{ID: id, Service: service, Kind: kind, Message: msg, At: time.Now()}
		if kind == release.KindPromoted {
			e.Release = r1
		}
		if _, err := s.d.RecordEvents(ctx, []release.Event{e}); err != nil {
			t.Fatal(err)
		}
	}
	record("p", "shop-web", release.KindPromoted, "")
	post("/app/projects/shop/services/web/env", url.Values{"name": {"A"}, "value": {"b"}}) // publishes the route
	record("c", "other-api", "incident.service_down", "another project")
	record("a", "shop-web", "incident.service_down", "container shop-web-r1-1 says password")
	stranger := s.browser()
	see := func(want int) string {
		t.Helper()
		code, body, _ := stranger.do("GET", "/status/shop", "")
		if code != want {
			t.Fatalf("want %d, got %d %s", want, code, body)
		}
		return body
	}
	off := see(http.StatusNotFound)
	if code, none, _ := stranger.do("GET", "/status/nothing", ""); code != http.StatusNotFound || none != off {
		t.Fatal("a stranger can tell a project without a page from none at all")
	}
	if code := stranger.form("/app/projects/shop/status-page", url.Values{"on": {"on"}}); code == http.StatusNoContent {
		t.Fatal("a stranger switched it on")
	}
	post("/app/projects/shop/status-page", url.Values{"on": {"on"}})
	body := see(http.StatusOK)
	for _, want := range []string{"Something does not answer", "web</h2>", "does not answer, for", " of the time since "} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in %s", want, body)
		}
	}
	for _, never := range []string{"password", "secret-name", "worker", "another project", "/app/", r1} {
		if strings.Contains(body, never) {
			t.Errorf("the public page tells %q", never)
		}
	}
	post("/app/projects/shop/status-page", url.Values{})
	see(http.StatusNotFound) // at once, not when the kept page is old
}
