package api

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

type fakeGitHub struct {
	converted []string
	saved     []github.Credentials
	links     map[string]string
	repos     []github.Repo
}

func (f *fakeGitHub) Convert(_ context.Context, code string) (github.Credentials, error) {
	f.converted = append(f.converted, code)
	return github.Credentials{ID: 42, Slug: "zyphron-x", HTMLURL: "https://github.com/apps/zyphron-x"}, nil
}

func (f *fakeGitHub) Save(_ context.Context, c github.Credentials) error {
	f.saved = append(f.saved, c)
	return nil
}

func (f *fakeGitHub) Repos(context.Context) ([]github.Repo, error) { return f.repos, nil }

func (f *fakeGitHub) LinkRepo(_ context.Context, project, service, repo, branch string) error {
	if project+"/"+service != "shop/web" {
		return compile.ErrNotFound
	}
	f.links[project+"/"+service] = repo + "@" + branch
	return nil
}

func (f *fakeGitHub) RepoFor(_ context.Context, project, service string) (string, string, error) {
	l, ok := f.links[project+"/"+service]
	if !ok {
		return "", "", nil
	}
	repo, branch, _ := strings.Cut(l, "@")
	return repo, branch, nil
}

// A manual run of a linked service builds the linked repository, by default
// its deploy branch.
func TestManualRunUsesLinkedRepo(t *testing.T) {
	gh := &fakeGitHub{links: map[string]string{"shop/web": "acme/shop@main"}}
	runs := &fakeRuns{running: map[string]bool{}, runs: map[string]db.Run{}, services: map[string]bool{"shop/web": true, "shop/api": true}}
	h := NewWith(Config{Store: newFake(), Runs: runs, RunStore: runs,
		GitHub: &GitHubConfig{PublicURL: "https://zy.example.com", App: gh, Links: gh, Webhook: http.NotFoundHandler()}})
	if rec := do(t, h, "POST", "/v1/projects/shop/services/web/runs", "owner-t", `{}`); rec.Code != http.StatusCreated {
		t.Fatalf("run: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/projects/shop/services/web/runs", "owner-t", `{"ref":"v2"}`); rec.Code != http.StatusCreated {
		t.Fatalf("run: %d %s", rec.Code, rec.Body)
	}
	if got := runs.started; got[0].Repo != "acme/shop" || got[0].Ref != "main" || got[0].Branch != "main" || got[1].Ref != "v2" || got[1].Branch != "" {
		t.Fatalf("requests %+v", got)
	}
	if rec := do(t, h, "POST", "/v1/projects/shop/services/api/runs", "owner-t", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("an unlinked service without ref: %d", rec.Code)
	}
}

func newGitHubAPI() (http.Handler, *fakeGitHub, *int) {
	gh := &fakeGitHub{links: map[string]string{}}
	hooks := 0
	h := NewWith(Config{Store: newFake(), GitHub: &GitHubConfig{PublicURL: "https://zy.example.com", App: gh, Links: gh,
		Webhook: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hooks++; w.WriteHeader(http.StatusAccepted) })}})
	return h, gh, &hooks
}

func TestGitHubSetupFlow(t *testing.T) {
	h, gh, _ := newGitHubAPI()
	if rec := do(t, h, "GET", "/v1/github/manifest", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("manifest without a token: %d", rec.Code)
	}
	rec := do(t, h, "GET", "/v1/github/manifest", "owner-t", "")
	var out struct {
		Manifest map[string]any `json:"manifest"`
		SetupURL string         `json:"setup_url"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Manifest["redirect_url"] != "https://zy.example.com/api/github/callback" {
		t.Fatalf("manifest: %d %s", rec.Code, rec.Body)
	}
	u, err := url.Parse(out.SetupURL)
	if err != nil || u.Host != "zy.example.com" || u.Path != "/api/github/setup" || len(u.Query().Get("state")) < 20 {
		t.Fatalf("setup url %q", out.SetupURL)
	}
	state := u.Query().Get("state")

	page := do(t, h, "GET", "/api/github/setup?state="+state, "", "")
	body := html.UnescapeString(page.Body.String())
	if page.Code != 200 || !strings.Contains(body, `action="https://github.com/settings/apps/new?state=`+state+`"`) ||
		!strings.Contains(body, `"default_events":["push","pull_request","installation","installation_repositories"]`) {
		t.Fatalf("setup page: %d %s", page.Code, page.Body)
	}
	if page := do(t, h, "GET", "/api/github/setup?state="+state+"&org=acme", "", ""); !strings.Contains(page.Body.String(), "https://github.com/organizations/acme/settings/apps/new") {
		t.Fatalf("org setup page: %s", page.Body)
	}
	if page := do(t, h, "GET", "/api/github/setup?state=forged", "", ""); page.Code != http.StatusBadRequest {
		t.Fatalf("setup with a forged state: %d", page.Code)
	}

	if rec := do(t, h, "GET", "/api/github/callback?code=c0de&state=forged", "", ""); rec.Code != http.StatusBadRequest || len(gh.converted) != 0 {
		t.Fatalf("callback with a forged state: %d, converted %v", rec.Code, gh.converted)
	}
	rec = do(t, h, "GET", "/api/github/callback?code=c0de&state="+state, "", "")
	if rec.Code != 200 || len(gh.saved) != 1 || gh.converted[0] != "c0de" ||
		!strings.Contains(rec.Body.String(), "https://github.com/apps/zyphron-x/installations/new") {
		t.Fatalf("callback: %d %s, saved %v", rec.Code, rec.Body, gh.saved)
	}
	if rec := do(t, h, "GET", "/api/github/callback?code=c0de&state="+state, "", ""); rec.Code != http.StatusBadRequest || len(gh.saved) != 1 {
		t.Fatalf("a state used twice: %d", rec.Code)
	}
}

func TestGitHubWebhookAndLinks(t *testing.T) {
	h, gh, hooks := newGitHubAPI()
	if rec := do(t, h, "POST", "/api/github/webhook", "", `{}`); rec.Code != http.StatusAccepted || *hooks != 1 {
		t.Fatalf("webhook: %d", rec.Code)
	}
	for body, want := range map[string]int{
		`{"repo":"acme/shop","branch":"main"}`:    http.StatusNoContent,
		`{"repo":"acme/shop"}`:                    http.StatusBadRequest,
		`{"repo":"https://github.com/acme/shop"}`: http.StatusBadRequest,
		`{"repo":"acme/shop","branch":"-x"}`:      http.StatusBadRequest,
		`{"repo":"acme/shop","branch":"a..b"}`:    http.StatusBadRequest,
		`{"repo":"","branch":""}`:                 http.StatusNoContent, // unlink
	} {
		if rec := do(t, h, "PUT", "/v1/projects/shop/services/web/repo", "owner-t", body); rec.Code != want {
			t.Fatalf("link %s: %d %s (want %d)", body, rec.Code, rec.Body, want)
		}
	}
	if rec := do(t, h, "PUT", "/v1/projects/shop/services/nope/repo", "owner-t", `{"repo":"acme/shop","branch":"main"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown service: %d", rec.Code)
	}
	if rec := do(t, h, "PUT", "/v1/projects/shop/services/web/repo", "agent-t", `{"repo":"acme/shop","branch":"main"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("agent linked a repo: %d", rec.Code)
	}
	_ = do(t, h, "PUT", "/v1/projects/shop/services/web/repo", "owner-t", `{"repo":"acme/shop","branch":"main"}`)
	if gh.links["shop/web"] != "acme/shop@main" {
		t.Fatalf("links %v", gh.links)
	}
	_ = do(t, h, "PUT", "/v1/projects/shop/services/web/repo", "owner-t", `{"repo":""}`)
	if gh.links["shop/web"] != "@" {
		t.Fatalf("links %v", gh.links)
	}
}
