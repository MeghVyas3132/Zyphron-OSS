package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
)

// GitHubApp creates the server's GitHub App from the manifest flow.
type GitHubApp interface {
	// Repos lists the repositories the app is installed on.
	Repos(ctx context.Context) ([]github.Repo, error)
	Convert(ctx context.Context, code string) (github.Credentials, error)
	Save(ctx context.Context, c github.Credentials) error
}

// LinkStore keeps which repository and branch each service is built from.
type LinkStore interface {
	LinkRepo(ctx context.Context, project, service, repo, branch string) error
	RepoFor(ctx context.Context, project, service string) (repo, branch string, err error)
}

// GitHubConfig turns on the GitHub routes.
type GitHubConfig struct {
	PublicURL string // where GitHub reaches this server (https://...)
	App       GitHubApp
	Links     LinkStore
	Webhook   http.Handler // github.Webhook
}

// setupStates are the one-time states of manifest flows in progress: the
// callback only accepts a code that comes back with one of them, so nobody
// but the owner can make the server adopt an app.
type setupStates struct {
	mu sync.Mutex
	m  map[string]time.Time
}

const setupTTL = time.Hour

func (s *setupStates) issue() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	st := hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, exp := range s.m {
		if now.After(exp) {
			delete(s.m, k)
		}
	}
	s.m[st] = now.Add(setupTTL)
	return st
}

func (s *setupStates) valid(st string, consume bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.m[st]
	if !ok || time.Now().After(exp) {
		return false
	}
	if consume {
		delete(s.m, st)
	}
	return true
}

func (s *server) mountGitHub(mux *http.ServeMux, cfg *GitHubConfig) {
	s.github, s.states = cfg, &setupStates{m: map[string]time.Time{}}
	mux.Handle("GET /v1/github/manifest", s.auth("owner", s.githubManifest))
	mux.Handle("GET /v1/github/repos", s.auth("owner", s.githubRepos))
	mux.HandleFunc("GET /api/github/setup", s.githubSetup)
	mux.HandleFunc("GET /api/github/callback", s.githubCallback)
	mux.Handle("POST /api/github/webhook", cfg.Webhook)
	mux.Handle("PUT /v1/projects/{p}/services/{s}/repo", s.auth("owner", s.linkRepo))
}

func (s *server) githubManifest(w http.ResponseWriter, _ *http.Request) {
	st := s.states.issue()
	writeJSON(w, http.StatusOK, map[string]any{
		"manifest":  github.Manifest(s.github.PublicURL),
		"setup_url": strings.TrimRight(s.github.PublicURL, "/") + "/api/github/setup?state=" + st,
		"expires":   time.Now().Add(setupTTL).UTC(),
	})
}

func (s *server) githubRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := s.github.App.Repos(r.Context())
	if err != nil {
		s.refuseRepos(w, err)
		return
	}
	if repos == nil {
		repos = []github.Repo{}
	}
	writeJSON(w, http.StatusOK, repos)
}

func (s *server) refuseRepos(w http.ResponseWriter, err error) {
	code := http.StatusBadGateway
	if errors.Is(err, github.ErrNotSetUp) {
		code = http.StatusConflict
	}
	writeError(w, code, err.Error())
}

var orgRe = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

var setupPage = template.Must(template.New("setup").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Create the Zyphron GitHub App</title></head>
<body>
<form method="post" action="{{.Action}}">
<input type="hidden" name="manifest" value="{{.Manifest}}">
<p>Zyphron will create a private GitHub App with read access to code and write access to checks, deployments and pull request comments.</p>
<button type="submit">Create the GitHub App</button>
</form>
<script>document.forms[0].submit()</script>
</body></html>
`))

// githubSetup posts the manifest to GitHub (GitHub only takes it as a form post).
func (s *server) githubSetup(w http.ResponseWriter, r *http.Request) {
	st := r.URL.Query().Get("state")
	if !s.states.valid(st, false) {
		writeError(w, http.StatusBadRequest, "this setup link has expired; run zyphron github setup again")
		return
	}
	action := "https://github.com/settings/apps/new"
	if org := r.URL.Query().Get("org"); org != "" {
		if !orgRe.MatchString(org) {
			writeError(w, http.StatusBadRequest, "invalid organization name")
			return
		}
		action = "https://github.com/organizations/" + org + "/settings/apps/new"
	}
	manifest, _ := json.Marshal(github.Manifest(s.github.PublicURL))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; form-action https://github.com")
	_ = setupPage.Execute(w, map[string]string{"Action": action + "?state=" + url.QueryEscape(st), "Manifest": string(manifest)})
}

var donePage = template.Must(template.New("done").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>GitHub App created</title></head>
<body>
<p>The GitHub App <b>{{.Slug}}</b> is set up.</p>
<p>Next, <a href="{{.Install}}">install it on the repositories Zyphron should build</a>,
then link a service: <code>zyphron services link &lt;project&gt;/&lt;service&gt; --repo owner/name</code>.</p>
</body></html>
`))

func (s *server) githubCallback(w http.ResponseWriter, r *http.Request) {
	if !s.states.valid(r.URL.Query().Get("state"), true) {
		writeError(w, http.StatusBadRequest, "unknown or expired setup state; run zyphron github setup again")
		return
	}
	c, err := s.github.App.Convert(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		s.log.Error("github app conversion", "err", err)
		writeError(w, http.StatusBadGateway, "GitHub did not hand over the app's credentials; run zyphron github setup again")
		return
	}
	if err := s.github.App.Save(r.Context(), c); err != nil {
		s.fail(w, "save github app", err)
		return
	}
	s.audit(r, "github.app", map[string]any{"id": c.ID, "slug": c.Slug})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = donePage.Execute(w, map[string]string{"Slug": c.Slug, "Install": strings.TrimRight(c.HTMLURL, "/") + "/installations/new"})
}

var branchRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)

// validBranch is a conservative subset of git's ref name rules.
func validBranch(b string) bool {
	return branchRe.MatchString(b) && !strings.HasPrefix(b, "-") && !strings.HasPrefix(b, "/") && !strings.HasSuffix(b, "/") &&
		!strings.HasSuffix(b, ".lock") && !strings.Contains(b, "..") && !strings.Contains(b, "//")
}

func (s *server) linkRepo(w http.ResponseWriter, r *http.Request) {
	project, service := r.PathValue("p"), r.PathValue("s")
	var body struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Repo != "" && !github.ValidRepo(body.Repo) {
		writeError(w, http.StatusBadRequest, "repo must be owner/name")
		return
	}
	if body.Repo != "" && !validBranch(body.Branch) {
		writeError(w, http.StatusBadRequest, "branch is required and must be a valid branch name")
		return
	}
	if err := s.github.Links.LinkRepo(r.Context(), project, service, body.Repo, body.Branch); err != nil {
		s.fail(w, "link repo", err)
		return
	}
	s.audit(r, "service.link", map[string]string{"project": project, "service": service, "repo": body.Repo, "branch": body.Branch})
	w.WriteHeader(http.StatusNoContent)
}
