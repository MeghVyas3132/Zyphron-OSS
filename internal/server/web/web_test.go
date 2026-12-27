package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func pages(t *testing.T, edit func(*Config)) http.Handler {
	t.Helper()
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	cfg := Config{API: api, URL: "https://zyphron.test"}
	if edit != nil {
		edit(&cfg)
	}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

// Strangers get the landing page and the login page. There is no sign-up, and
// the dashboard says nothing about what exists in it.
func TestStrangersSeeOnlyLandingAndLogin(t *testing.T) {
	h := pages(t, nil)
	for _, p := range []string{"/", "/login"} {
		rec := get(h, p)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", p, rec.Code)
		}
		body := strings.ToLower(rec.Body.String())
		for _, no := range []string{"sign up", "signup", "href=\"/register", "create an account", "style=", "<script>"} {
			if strings.Contains(body, no) {
				t.Errorf("%s contains %q", p, no)
			}
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe") {
			t.Errorf("%s: policy %q", p, csp)
		}
	}
	for _, p := range []string{"/signup", "/register", "/v1/whatever"} {
		if rec := get(h, p); rec.Code != http.StatusTeapot { // the API's to answer
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	for _, p := range []string{"/app/", "/app/projects/shop", "/app/projects/shop/web", "/app/runs/x/logs", "/app/settings", "/app/stream", "/app/no-such-page"} {
		rec := get(h, p)
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
			t.Errorf("%s: %d to %q", p, rec.Code, rec.Header().Get("Location"))
		}
	}
	for _, p := range []string{"/app/projects", "/app/projects/shop/services/web/deploy", "/app/settings/passkeys/begin"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", p, nil))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("POST %s: %d", p, rec.Code)
		}
	}
	if rec := get(pages(t, func(c *Config) { c.NoLanding = true }), "/"); rec.Header().Get("Location") != "/login" {
		t.Errorf("landing off: %d %v", rec.Code, rec.Header())
	}
}

func TestOtherSitesCannotPost(t *testing.T) {
	h := pages(t, nil)
	for site, want := range map[string]int{"cross-site": http.StatusForbidden, "same-site": http.StatusForbidden, "same-origin": http.StatusOK, "": http.StatusOK} {
		r := httptest.NewRequest("POST", "https://zyphron.test/login/begin", nil)
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%q: %d, want %d", site, rec.Code, want)
		}
	}
}

func TestLoginStaysOnTheDashboard(t *testing.T) {
	for next, want := range map[string]string{
		"/app/projects/shop?x=1": "/app/projects/shop?x=1", "": "/app/", "https://evil.test/app/": "/app/", "//evil.test/app/": "/app/",
		"/login": "/app/", `/app/\evil.test`: "/app/", "javascript:alert(1)": "/app/", "/app/\r\nX: y": "/app/",
	} {
		if got := nextPage(next); got != want {
			t.Errorf("%q goes to %q, want %q", next, got, want)
		}
	}
}

func TestDashboardAddress(t *testing.T) {
	if got := DefaultURL(compile.Base{Domain: "zyphron.test"}, "127.0.0.1:7800"); got != "https://zyphron.test" {
		t.Error(got)
	}
	if got := DefaultURL(compile.Base{Domain: "localhost"}, "127.0.0.1:7801"); got != "http://localhost:7801" {
		t.Error(got)
	}
	for _, bad := range []string{"http://zyphron.test", "zyphron.test", "https://zyphron.test/sub"} {
		if _, err := New(Config{URL: bad}); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestAssets(t *testing.T) {
	h := pages(t, nil)
	r := httptest.NewRequest("GET", "/static/app.css", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Errorf("%d %v", rec.Code, rec.Header())
	}
	for _, p := range []string{"/static/", "/static/nope.js", "/static/%2e%2e/web.go"} {
		if rec := get(h, p); rec.Code == http.StatusOK {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
}

func TestWords(t *testing.T) {
	for in, want := range map[string]string{"ghcr.io/acme/shop:1.8.1": "acme/shop:1.8.1", "nginx:1": "nginx:1",
		"127.0.0.1:5000/shop/web@sha256:abcdef0123456789": "shop/web@abcdef0123"} {
		if got := shortImage(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	for in, want := range map[string]string{"error rate 7%": "Error rate 7%", "https://x.test is down": "https://x.test is down", "p95 3 ms": "p95 3 ms", "": ""} {
		if got := sentence(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	if got := kindName("host.disk_low.resolved"); got != "Resolved: disk low" {
		t.Error(got)
	}
	w := httptest.NewRecorder()
	trigger(w, "zy:done", map[string]string{"message": "é 🚂\n"})
	if got := w.Header().Get("HX-Trigger"); got != `{"zy:done":{"message":"\u00e9 \ud83d\ude82\n"}}` {
		t.Error(got)
	}
}
