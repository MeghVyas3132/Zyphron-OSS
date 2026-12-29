//go:build integration

package web

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare/cftest"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

var b64 = base64.RawURLEncoding

// device is a passkey in software: what a browser and its authenticator
// answer to the server's challenges.
type device struct {
	id     []byte
	key    *ecdsa.PrivateKey
	handle []byte
	count  uint32
	origin string
	noUV   bool // the person was not verified
}

func newDevice(t *testing.T, origin string) *device {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	d := &device{id: make([]byte, 16), key: key, handle: ownerHandle, origin: origin}
	_, _ = rand.Read(d.id)
	return d
}

func (d *device) client(kind, challenge string) []byte {
	b, _ := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": d.origin, "crossOrigin": false})
	return b
}

func (d *device) authData(rp string, attested []byte) []byte {
	h := sha256.Sum256([]byte(rp))
	flags := byte(0x05) // present, verified
	if d.noUV {
		flags = 0x01
	}
	if attested != nil {
		flags |= 0x40
	}
	d.count++
	return append(binary.BigEndian.AppendUint32(append(h[:], flags), d.count), attested...)
}

func (d *device) create(t *testing.T, rp, challenge string) string {
	t.Helper()
	pub, err := d.key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	xy := pub.Bytes()[1:]
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: xy[:32], -3: xy[32:]})
	if err != nil {
		t.Fatal(err)
	}
	att := make([]byte, 16)
	att = append(binary.BigEndian.AppendUint16(att, uint16(len(d.id))), d.id...)
	obj, err := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": d.authData(rp, append(att, cose...))})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"id": b64.EncodeToString(d.id), "rawId": b64.EncodeToString(d.id), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64.EncodeToString(d.client("webauthn.create", challenge)), "attestationObject": b64.EncodeToString(obj)}})
	return string(b)
}

func (d *device) get(t *testing.T, rp, challenge string) string {
	t.Helper()
	client, data := d.client("webauthn.get", challenge), d.authData(rp, nil)
	ch := sha256.Sum256(client)
	sum := sha256.Sum256(append(append([]byte{}, data...), ch[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, d.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"id": b64.EncodeToString(d.id), "rawId": b64.EncodeToString(d.id), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64.EncodeToString(client), "authenticatorData": b64.EncodeToString(data),
			"signature": b64.EncodeToString(sig), "userHandle": b64.EncodeToString(d.handle)}})
	return string(b)
}

type site struct {
	t   *testing.T
	d   *db.DB
	url string

	cfToken string // the token the stand-in for Cloudflare accepts
	runs    *starts
}

// starts records runs without building anything.
type starts struct {
	d    *db.DB
	fail error
	last pipeline.Request
}

func (s *starts) Start(ctx context.Context, r pipeline.Request) (string, error) {
	if s.fail != nil {
		return "", s.fail
	}
	s.last = r
	return s.d.CreateRun(ctx, db.Run{Project: r.Project, Service: r.Service, Trigger: r.Trigger, Ref: r.Ref, Branch: r.Branch, Repo: r.Repo}, []string{"build"})
}
func (*starts) Cancel(string) bool               { return false }
func (*starts) CancelPR(string, string, int) int { return 0 }

// gitHub is a GitHub App installed on two repositories of a stand-in GitHub.
func gitHub(t *testing.T, d *db.DB, box *secret.Box) *github.Settings {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations":
			_, _ = io.WriteString(w, `[{"id":7}]`)
		case "/app/installations/7/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"token":"t","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/installation/repositories":
			_, _ = io.WriteString(w, `{"repositories":[{"full_name":"acme/old","default_branch":"main","pushed_at":"2025-01-01T00:00:00Z"},`+
				`{"full_name":"acme/My_Blog","default_branch":"trunk","private":true,"pushed_at":"2026-01-01T00:00:00Z"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	gh := &github.Settings{Secrets: d, Box: box, API: srv.URL}
	if err := gh.Save(t.Context(), github.Credentials{ID: 1, Slug: "zyphron-x", HTMLURL: "https://github.com/apps/zyphron-x", WebhookSecret: "w",
		PEM: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}); err != nil {
		t.Fatal(err)
	}
	return gh
}

func newSite(t *testing.T) *site {
	t.Helper()
	pg, _ := testutil.StartPostgres(t)
	ctx := context.Background()
	d, err := db.Open(ctx, pg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	base := compile.Base{Domain: "zyphron.test", Network: "zyphron", DefaultMemoryMB: 256, PublicIP: netip.MustParseAddr("203.0.113.7")}
	key := filepath.Join(t.TempDir(), "key")
	if _, err := secret.Generate(key); err != nil {
		t.Fatal(err)
	}
	box, err := secret.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	const cfToken = "cf-token-0123456789-0123456789-012345"
	dns := &dnsconn.Conn{Secrets: d, Box: box, Base: base, API: cftest.New(t, cfToken, "zyphron.test").URL}
	gh := gitHub(t, d, box)
	s := &site{t: t, d: d, cfToken: cfToken, runs: &starts{d: d}}
	apiH, _ := api.NewServer(api.Config{Store: d, Model: d, Domains: d, Adopted: d, Ops: d, Base: base, DNS: dns, Runs: s.runs, RunStore: d,
		GitHub: &api.GitHubConfig{PublicURL: "https://zy.example.com", App: gh, Links: d, Webhook: http.NotFoundHandler()}})
	var h http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	s.url = "http://localhost:" + u.Port()
	if h, err = New(Config{DB: d, API: apiH, Base: base, URL: s.url, DNS: dns, GitHub: gh}); err != nil {
		t.Fatal(err)
	}
	return s
}

// browser keeps its own cookies.
type browser struct {
	*site
	c *http.Client
}

func (s *site) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{site: s, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) do(method, path, body string) (int, string, http.Header) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.url+path, strings.NewReader(body))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if strings.HasPrefix(path, "/app/") && method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out), resp.Header
}

func (b *browser) form(path string, v url.Values) int {
	b.t.Helper()
	code, _, _ := b.do("POST", path, v.Encode())
	return code
}

func (b *browser) challenge(path string) string {
	b.t.Helper()
	code, body, _ := b.do("POST", path+"/begin", "")
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal([]byte(body), &o); code != http.StatusOK || err != nil || o.PublicKey.Challenge == "" {
		b.t.Fatalf("%s: %d %s", path, code, body)
	}
	return o.PublicKey.Challenge
}

func (b *browser) in() bool {
	code, _, _ := b.do("GET", "/app/", "")
	return code == http.StatusOK
}

func (b *browser) login(d *device) int {
	code, _, _ := b.do("POST", "/login/finish", d.get(b.t, "localhost", b.challenge("/login")))
	return code
}

func init() { streamCheck = 200 * time.Millisecond }

func TestPasskeyLogin(t *testing.T) {
	ctx := context.Background()
	s := newSite(t)
	tok, err := s.d.CreatePasskeyLink(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	link := "/passkey/" + tok
	key := newDevice(t, s.url)

	// Before any passkey exists, nothing logs in.
	if code := s.browser().login(key); code != http.StatusUnauthorized {
		t.Fatalf("an unknown passkey: %d", code)
	}
	// The link adds one, from the right origin only, once.
	b := s.browser()
	wrong := newDevice(t, "http://app.localhost")
	if code, body, _ := b.do("POST", link+"/finish", wrong.create(t, "localhost", b.challenge(link))); code != http.StatusBadRequest {
		t.Fatalf("another origin: %d %s", code, body)
	}
	if code, body, _ := b.do("POST", link+"/finish?name=Laptop", key.create(t, "localhost", b.challenge(link))); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, body)
	}
	if !b.in() {
		t.Fatal("adding the passkey did not log in")
	}
	if code, _, _ := s.browser().do("GET", link, ""); code != http.StatusNotFound {
		t.Fatalf("the link still works: %d", code)
	}

	// Log in elsewhere, then what must not work.
	c := s.browser()
	if c.in() {
		t.Fatal("in without logging in")
	}
	ch := c.challenge("/login")
	answer := key.get(t, "localhost", ch)
	if code, body, _ := c.do("POST", "/login/finish?next=/app/runs", answer); code != http.StatusOK || !strings.Contains(body, `"/app/runs"`) {
		t.Fatalf("login: %d %s", code, body)
	}
	if !c.in() {
		t.Fatal("login did not open a session")
	}
	x := s.browser()
	if code, _, _ := x.do("POST", "/login/finish", answer); code != http.StatusBadRequest || x.in() {
		t.Fatalf("a replayed answer without its cookie: %d", code)
	}
	stranger := newDevice(t, s.url)
	stranger.id = key.id // the right name, another key
	if code := x.login(stranger); code != http.StatusUnauthorized {
		t.Fatalf("a forged signature: %d", code)
	}
	key.noUV = true
	if code := x.login(key); code != http.StatusUnauthorized {
		t.Fatalf("an unverified person: %d", code)
	}
	key.noUV = false
	key.origin = "http://app.localhost"
	if code := x.login(key); code != http.StatusUnauthorized {
		t.Fatalf("an app's subdomain phishing the passkey: %d", code)
	}
	key.origin = s.url
	clone := *key
	clone.count = 0
	if code := x.login(&clone); code != http.StatusUnauthorized {
		t.Fatalf("a copied passkey: %d", code)
	}
	if x.in() {
		t.Fatal("a refused login opened a session")
	}

	// The last passkey stays; logging out ends the session on the server.
	if code, _, _ := c.do("POST", "/app/settings/passkeys/"+b64.EncodeToString(key.id)+"/remove", ""); code != http.StatusConflict {
		t.Fatalf("removed the last passkey: %d", code)
	}
	u, _ := url.Parse(s.url)
	old := c.c.Jar.Cookies(u)
	c.do("POST", "/app/logout", "")
	c.c.Jar.SetCookies(u, old)
	if c.in() || !b.in() {
		t.Fatal("logging out: this session must end, the other must not")
	}

	// A second passkey; removing the first logs its browsers out.
	second := newDevice(t, s.url)
	if code, body, _ := b.do("POST", "/app/settings/passkeys/finish?name=Phone", second.create(t, "localhost", b.challenge("/app/settings/passkeys"))); code != http.StatusOK {
		t.Fatalf("second passkey: %d %s", code, body)
	}
	if code := c.login(second); code != http.StatusOK {
		t.Fatalf("login with the second: %d", code)
	}
	if code, _, _ := c.do("POST", "/app/settings/passkeys/"+b64.EncodeToString(key.id)+"/remove", ""); code != http.StatusNoContent {
		t.Fatalf("remove: %d", code)
	}
	if b.in() || !c.in() {
		t.Fatal("the removed passkey's session goes on, or the other's ended")
	}
}

func TestDashboardActions(t *testing.T) {
	s := newSite(t)
	tok, _ := s.d.CreatePasskeyLink(context.Background(), time.Minute)
	b, key := s.browser(), newDevice(t, s.url)
	if code, body, _ := b.do("POST", "/passkey/"+tok+"/finish", key.create(t, "localhost", b.challenge("/passkey/"+tok))); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	for _, p := range []string{"/app/", "/app/runs", "/app/activity", "/app/incidents", "/app/settings"} { // an empty install
		if code, body, _ := b.do("GET", p, ""); code != http.StatusOK {
			t.Errorf("%s: %d %s", p, code, body)
		}
	}
	post := func(path, form string, want int) http.Header {
		t.Helper()
		code, body, hd := b.do("POST", path, form)
		if code != want {
			t.Fatalf("%s: %d %s %s", path, code, body, hd.Get("HX-Trigger"))
		}
		return hd
	}
	post("/app/projects", "name=shop", http.StatusNoContent)
	if hd := post("/app/projects", "name=shop", http.StatusConflict); !strings.Contains(hd.Get("HX-Trigger"), "already exists") {
		t.Errorf("no reason given: %v", hd)
	}
	post("/app/projects/shop/services", "name=web&port=8080", http.StatusNoContent)
	post("/app/projects/shop/services", "name=web&port=9", http.StatusConflict) // adds, never changes
	web := "/app/projects/shop/services/web"
	post(web+"/env", "name=API_KEY&value=hunter2", http.StatusNoContent)
	post(web+"/env", "name=OTHER&value=x", http.StatusNoContent)
	post(web+"/env/remove", "name=OTHER", http.StatusNoContent)
	post(web+"/cron", "name=nightly&schedule=0+2+*+*+*&command=app+report", http.StatusNoContent)
	post(web+"/settings", "port=9090&replicas=two", http.StatusBadRequest)
	post(web+"/settings", "port=9090&replicas=2&strategy=canary", http.StatusNoContent)
	post(web+"/deploy", "image=shop:1", http.StatusNoContent)
	code, body, _ := b.do("GET", "/app/projects/shop/web?tab=settings", "")
	for _, want := range []string{"API_KEY", "nightly", `value="9090"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the service page (%d) lacks %q", code, want)
		}
	}
	if _, now, _ := b.do("GET", "/app/projects/shop/web", ""); !strings.Contains(now, "shop:1") || !strings.Contains(now, "Promote now") {
		t.Error("the service page does not show the release that is running")
	}
	if strings.Contains(body, "hunter2") || strings.Contains(body, ">OTHER<") {
		t.Error("the page shows a variable's value, or a removed one")
	}
	post(web+"/cron/remove", "name=nightly", http.StatusNoContent)
	post(web+"/abort", "", http.StatusNoContent)
	if code, _, _ := b.do("GET", "/app/projects/shop", ""); code != http.StatusOK {
		t.Errorf("project page: %d", code)
	}
	if code, _, _ := b.do("GET", "/app/projects/nope", ""); code != http.StatusNotFound {
		t.Errorf("a project that does not exist: %d", code)
	}
	// What the forms save, they show again exactly, so saving a page unchanged
	// changes nothing.
	post(web+"/container", url.Values{"command": {"sh -c 'a && b'"}, "release_command": {`app "x y"`}, "volumes": {"data:/d\r\n/etc/x:/x:ro\r\n"}, "networks": {"legacy_default"}}.Encode(), http.StatusNoContent)
	post(web+"/container", url.Values{"command": {"sh -c 'a"}}.Encode(), http.StatusBadRequest)
	post(web+"/http", url.Values{"request_headers": {"X-Ip: {client_ip}"}, "response_headers": {"-Server\r\nX-A: b"}, "redirects": {"/a /b 301\n/c /d"}}.Encode(), http.StatusNoContent)
	post(web+"/http", "redirects=nowhere", http.StatusBadRequest)
	snap, err := s.d.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	svc := snap.Projects[0].Services[0]
	if len(svc.Command) != 3 || svc.Command[2] != "a && b" || len(svc.Volumes) != 2 || !svc.Volumes[1].ReadOnly || svc.NoHeal != true ||
		len(svc.HTTP.Redirects) != 2 || svc.HTTP.Redirects[0].Status != 301 {
		t.Errorf("saved %+v %+v", svc, svc.HTTP)
	}
	_, body, _ = b.do("GET", "/app/projects/shop/web?tab=settings", "")
	body = html.UnescapeString(body)
	for _, want := range []string{"sh -c 'a && b'", "app 'x y'", "data:/d\n/etc/x:/x:ro\n", "legacy_default", "X-Ip: {client_ip}", "-Server\nX-A: b", "/a /b 301\n/c /d\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("the service page lacks %q", want)
		}
	}
	// A script of several lines stays one: a browser sends \r\n.
	post(web+"/container", url.Values{"command": {"sh -c 'set -e\r\nexec app'"}}.Encode(), http.StatusNoContent)
	if snap, err = s.d.Snapshot(context.Background()); err != nil || snap.Projects[0].Services[0].Command[2] != "set -e\nexec app" {
		t.Errorf("saved %+q, %v", snap.Projects[0].Services[0].Command, err)
	}
	if _, body, _ = b.do("GET", "/app/projects/shop/web?tab=settings", ""); !strings.Contains(html.UnescapeString(body), "sh -c 'set -e\nexec app'</textarea>") {
		t.Error("the form lost the script's lines")
	}
	post(web+"/http", "", http.StatusNoContent) // empty: no rules

	post(web+"/delete", "confirm=shop", http.StatusBadRequest)
	if hd := post(web+"/delete", "confirm=web", http.StatusNoContent); !strings.Contains(hd.Get("HX-Trigger"), "/app/projects/shop") {
		t.Errorf("after deleting: %v", hd)
	}
	if code, _, _ := b.do("GET", "/app/projects/shop/web", ""); code != http.StatusNotFound {
		t.Errorf("a deleted service: %d", code)
	}
	post("/app/projects/shop/delete", "confirm=shop", http.StatusNoContent)
	if code, _, _ := b.do("GET", "/app/projects/shop", ""); code != http.StatusNotFound {
		t.Errorf("a deleted project: %d", code)
	}
	// Another site cannot delete with the owner's cookie.
	req, _ := http.NewRequest("POST", s.url+"/app/projects/shop/delete", strings.NewReader("confirm=shop"))
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, err := b.c.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a cross-site delete: %v %v", resp, err)
	}
	// The session opens the pages, never the API.
	if code, _, _ := b.do("GET", "/v1/events", ""); code != http.StatusUnauthorized {
		t.Errorf("the API took a session cookie: %d", code)
	}
}

// Cloudflare connected and addresses chosen from the pages.
func TestDashboardAddresses(t *testing.T) {
	s := newSite(t)
	tok, _ := s.d.CreatePasskeyLink(context.Background(), time.Minute)
	b, key := s.browser(), newDevice(t, s.url)
	if code, body, _ := b.do("POST", "/passkey/"+tok+"/finish", key.create(t, "localhost", b.challenge("/passkey/"+tok))); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	page := func(path, want string) {
		t.Helper()
		if code, body, _ := b.do("GET", path, ""); code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("%s: %d, want %q in %s", path, code, want, body)
		}
	}
	page("/app/settings", "Connect Cloudflare")
	if code := b.form("/app/settings/cloudflare", url.Values{"token": {"wrong"}}); code == http.StatusNoContent {
		t.Fatal("a wrong token accepted")
	}
	if code := b.form("/app/settings/cloudflare", url.Values{"token": {s.cfToken}}); code != http.StatusNoContent {
		t.Fatalf("connect: %d", code)
	}
	page("/app/settings", "points here")
	if _, body, _ := b.do("GET", "/app/settings", ""); strings.Contains(body, s.cfToken) {
		t.Fatal("the token is on the page")
	}
	page("/app/address?for=acme/Shop", `"subdomain":"shop"`)
	if code := b.form("/app/projects", url.Values{"name": {"shop"}, "subdomain": {"Store"}}); code != http.StatusNoContent {
		t.Fatalf("create: %d", code)
	}
	page("/app/address?name=store", `"free":false`)
	page("/app/projects/shop?tab=addresses", `value="store"`)
	if code := b.form("/app/projects/shop/address", url.Values{"subdomain": {"shop"}}); code != http.StatusNoContent {
		t.Fatalf("change: %d", code)
	}
	page("/app/address?name=store", `"free":true`)
	if code, _, _ := s.browser().do("GET", "/app/address?name=store", ""); code == http.StatusOK {
		t.Fatal("addresses are told to a stranger")
	}
	if code := b.form("/app/settings/cloudflare/disconnect", nil); code != http.StatusNoContent {
		t.Fatalf("disconnect: %d", code)
	}
}

// An app from a repository in one step, or nothing at all.
func TestDashboardNewApp(t *testing.T) {
	s := newSite(t)
	ctx := t.Context()
	tok, _ := s.d.CreatePasskeyLink(ctx, time.Minute)
	b, key := s.browser(), newDevice(t, s.url)
	if code, body, _ := b.do("POST", "/passkey/"+tok+"/finish", key.create(t, "localhost", b.challenge("/passkey/"+tok))); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if _, body, _ := b.do("GET", "/app/", ""); !strings.Contains(body, "New app") {
		t.Fatal("no way to make an app")
	}
	if _, body, _ := b.do("GET", "/app/repos", ""); strings.Index(body, "acme/My_Blog") > strings.Index(body, "acme/old") || !strings.Contains(body, "acme/old") {
		t.Fatalf("repositories, the latest first: %s", body)
	}
	projects := func() int {
		snap, err := s.d.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(snap.Projects)
	}
	// What cannot be started leaves nothing behind.
	s.runs.fail = errors.New("no builder")
	if code := b.form("/app/apps", url.Values{"repo": {"acme/My_Blog"}, "subdomain": {"blog"}}); code/100 == 2 || projects() != 0 {
		t.Fatalf("%d, %d projects left", code, projects())
	}
	s.runs.fail = nil
	if code := b.form("/app/apps", url.Values{"repo": {"acme/stranger"}, "subdomain": {"x"}}); code != http.StatusUnprocessableEntity || projects() != 0 {
		t.Fatalf("a repository without the app: %d", code)
	}
	if code, _, hd := b.do("POST", "/app/apps", url.Values{"repo": {"acme/my_blog"}, "subdomain": {"blog"}}.Encode()); code != http.StatusNoContent ||
		!strings.Contains(hd.Get("HX-Trigger"), "/app/runs/") {
		t.Fatalf("%d %v", code, hd)
	}
	if r := s.runs.last; r.Project != "my-blog" || r.Service != "web" || r.Repo != "acme/My_Blog" || r.Ref != "trunk" {
		t.Fatalf("run %+v", r)
	}
	if code := b.form("/app/apps", url.Values{"repo": {"acme/old"}, "subdomain": {"blog"}}); code != http.StatusConflict {
		t.Fatalf("an address in use: %d", code)
	}
}

// The machine, a container and an app's output, with an agent that answers.
func TestDashboardServerAndLogs(t *testing.T) {
	s := newSite(t)
	ctx := t.Context()
	tok, _ := s.d.CreatePasskeyLink(ctx, time.Minute)
	b, key := s.browser(), newDevice(t, s.url)
	if code, body, _ := b.do("POST", "/passkey/"+tok+"/finish", key.create(t, "localhost", b.challenge("/passkey/"+tok))); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	b.form("/app/projects", url.Values{"name": {"shop"}})
	b.form("/app/projects/shop/services", url.Values{"name": {"web"}, "port": {"8080"}})
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	if err := s.d.PutMetrics(ctx, []plan.MetricPoint{
		{At: at, Subject: "host", CPU: 0.7, Mem: 3 << 30, MemLimit: 8 << 30, DiskUsed: 20 << 30, DiskTotal: 40 << 30},
		{At: at, Subject: "s/shop-web", CPU: 0.25, Mem: 200 << 20, MemLimit: 256 << 20, Requests: 120, Errors: 3, Latency: []int{0, 120}},
		{At: at, Subject: "c/db", CPU: 0.1, Mem: 50 << 20}}); err != nil {
		t.Fatal(err)
	}
	// Without an agent the pages come anyway, and say so.
	_, body, _ := b.do("GET", "/app/server", "")
	for _, want := range []string{"What runs now could not be read", "3 GB of 8 GB", "/app/containers/db", "shop/web"} {
		if !strings.Contains(body, want) {
			t.Errorf("the server page without an agent lacks %q", want)
		}
	}

	agentToken, err := s.d.CreateToken(ctx, "agent")
	if err != nil {
		t.Fatal(err)
	}
	c := agent.Client{BaseURL: s.url, Token: agentToken}
	line := time.Now().UTC()
	go func() {
		for ctx.Err() == nil {
			q, ok, err := c.NextAsk(ctx, time.Second)
			if err != nil || !ok {
				continue
			}
			a := plan.Answer{Containers: []plan.ContainerInfo{{Name: "db", Subject: "c/db", Image: "postgres:17", State: "running", Status: "Up 3 days (healthy)"},
				{Name: "shop-web-1", Subject: "s/shop-web", Image: "shop:1", State: "running", Status: "Up 1 hour", Managed: true}}}
			switch {
			case q.Logs != nil && q.Logs.Since.After(line):
				a = plan.Answer{Logs: &plan.LogAnswer{Lines: []plan.LogLine{{At: line.Add(time.Second), Container: "db", Text: "and later"}}}}
			case q.Logs != nil:
				a = plan.Answer{Logs: &plan.LogAnswer{Lines: []plan.LogLine{{At: line, Container: "db", Text: "<b>ready</b> " + q.Logs.Search}}}}
			}
			_ = c.SendAnswer(ctx, q.ID, a)
		}
	}()
	for path, wants := range map[string][]string{
		"/app/server":                      {"Up 3 days (healthy)", "Up 1 hour", "Fullest disk"},
		"/app/server?last=30d":             {"Nothing measured in this time"}, // hours are added up later
		"/app/containers/db":               {"postgres:17", "50 MB", "/app/logs?of=container:db"},
		"/app/projects/shop/web?tab=usage": {"Server errors", "2.5%", "Use over time", "/app/logs?of=shop/web"},
		"/app/logs?of=shop/web":            {"/app/logs/stream?", "Follow"},
		"/app/logs?of=container:x":         {"/app/containers/x"},
	} {
		code, body, _ := b.do("GET", path, "")
		for _, want := range wants {
			if code != http.StatusOK || !strings.Contains(body, want) {
				t.Errorf("%s (%d) lacks %q", path, code, want)
			}
		}
	}
	for _, p := range []string{"/app/containers/nope", "/app/logs?of=host", "/app/logs"} {
		if code, _, _ := b.do("GET", p, ""); code != http.StatusNotFound {
			t.Errorf("%s: %d", p, code)
		}
	}
	// What is there, then what comes.
	req, _ := http.NewRequestWithContext(ctx, "GET", s.url+"/app/logs/stream?of=container:db&search=abc", nil)
	resp, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	buf, got := make([]byte, 4096), ""
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(got, "and later") && time.Now().Before(deadline); {
		n, err := resp.Body.Read(buf)
		got += string(buf[:n])
		if err != nil {
			break
		}
	}
	if !strings.Contains(got, "ready") || !strings.Contains(got, "abc") || !strings.Contains(got, "and later") || strings.Contains(got, "<b>") {
		t.Errorf("streamed %q", got)
	}
	// The stream ends soon after its session did.
	open, err := b.c.Get(s.url + "/app/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Body.Close() }()
	if _, err := s.d.CloseOtherSessions(ctx, "another"); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, open.Body); ended <- err }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("a stream goes on after its session was closed")
	}
}
