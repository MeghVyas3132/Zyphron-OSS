package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/source"
)

var repoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// AppProvider yields the GitHub App (Settings, or Static in tests).
type AppProvider interface {
	App(ctx context.Context) (*App, error)
}

type static struct{ a *App }

func (s static) App(context.Context) (*App, error) { return s.a, nil }

// Static provides a fixed app.
func Static(a *App) AppProvider { return static{a} }

// Source checks out a commit of a GitHub repository through the app's
// installation (pipeline.Source).
type Source struct {
	Apps   AppProvider
	Limits source.Limits // zero: source.DefaultLimits
}

// ValidRepo reports whether repo is a GitHub owner/name.
func ValidRepo(repo string) bool { return repoRe.MatchString(repo) && !strings.Contains(repo, "..") }

// Fetch resolves req.Ref to a commit and extracts its tarball into dir.
func (s Source) Fetch(ctx context.Context, req pipeline.Request, dir string) (string, error) {
	if !ValidRepo(req.Repo) {
		return "", fmt.Errorf("repository %q is not owner/name", req.Repo)
	}
	app, err := s.Apps.App(ctx)
	if err != nil {
		return "", err
	}
	inst := req.Installation
	if inst == 0 {
		if inst, err = app.Installation(ctx, req.Repo); err != nil {
			return "", err
		}
	}
	tok, err := app.InstallationToken(ctx, inst)
	if err != nil {
		return "", err
	}
	hc := httpClient(app)
	sha, err := resolve(ctx, app, hc, tok, req)
	if err != nil {
		return "", err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, app.api()+"/repos/"+req.Repo+"/tarball/"+sha, nil)
	if err != nil {
		return "", err
	}
	r.Header.Set("Authorization", "token "+tok)
	r.Header.Set("User-Agent", "zyphron")
	resp, err := hc.Do(r)
	if err != nil {
		return "", fmt.Errorf("download %s@%s: %w", req.Repo, sha, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s@%s: %s", req.Repo, sha, resp.Status)
	}
	lim := s.Limits
	if lim == (source.Limits{}) {
		lim = source.DefaultLimits
	}
	if err := source.Fetch(ctx, resp.Body, dir, lim); err != nil {
		return "", err
	}
	return sha, nil
}

// resolve turns a branch, tag or commit into the commit's sha.
func resolve(ctx context.Context, app *App, hc *http.Client, tok string, req pipeline.Request) (string, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet,
		app.api()+"/repos/"+req.Repo+"/commits/"+url.PathEscape(req.Ref), nil)
	if err != nil {
		return "", err
	}
	r.Header.Set("Authorization", "token "+tok)
	r.Header.Set("Accept", "application/vnd.github.sha")
	r.Header.Set("User-Agent", "zyphron")
	resp, err := hc.Do(r)
	if err != nil {
		return "", fmt.Errorf("resolve %s@%s: %w", req.Repo, req.Ref, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	sha := strings.TrimSpace(string(b))
	if resp.StatusCode != http.StatusOK || len(sha) != 40 {
		return "", fmt.Errorf("ref %q not found in %s (%s)", req.Ref, req.Repo, resp.Status)
	}
	return sha, nil
}

// httpClient follows redirects (the tarball lives on another host) without
// sending the token anywhere but the API's own host and port.
func httpClient(app *App) *http.Client {
	base := app.client()
	timeout := base.Timeout
	if timeout == 0 || timeout < 10*time.Minute {
		timeout = 10 * time.Minute // a large repository takes a while
	}
	return &http.Client{Transport: base.Transport, Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
			}
			return nil
		}}
}
