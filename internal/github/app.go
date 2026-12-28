// Package github is Zyphron's GitHub App: authentication, webhooks, source
// checkout and status reporting (spec §7.5). No personal access tokens.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultAPI is GitHub's REST API.
const DefaultAPI = "https://api.github.com"

// App authenticates as a GitHub App and as its installations.
type App struct {
	ID   int64
	Key  *rsa.PrivateKey
	API  string       // default DefaultAPI
	HTTP *http.Client // default: 30 s timeout
	Now  func() time.Time

	mu     sync.Mutex
	tokens map[int64]installationToken
}

type installationToken struct {
	token   string
	expires time.Time
}

// ParseKey reads the PEM private key GitHub issues for an app.
func ParseKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("github app key: no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github app key: %w", err)
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github app key is not an RSA key")
	}
	return rk, nil
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *App) api() string {
	if a.API != "" {
		return strings.TrimRight(a.API, "/")
	}
	return DefaultAPI
}

func (a *App) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// JWT returns the app's own token: RS256, issued 60 s in the past (clock
// drift), valid for 10 minutes from then, GitHub's limit.
func (a *App) JWT() (string, error) {
	iat := a.now().Add(-60 * time.Second).Unix()
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{"iat": iat, "exp": iat + 600, "iss": strconv.FormatInt(a.ID, 10)})
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(head) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

// InstallationToken returns a token for installation id, reused until five
// minutes before it expires.
func (a *App) InstallationToken(ctx context.Context, id int64) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t, ok := a.tokens[id]; ok && a.now().Before(t.expires.Add(-5*time.Minute)) {
		return t.token, nil
	}
	jwt, err := a.JWT()
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := a.do(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", id), "Bearer "+jwt, nil, &out); err != nil {
		return "", fmt.Errorf("installation token: %w", err)
	}
	if a.tokens == nil {
		a.tokens = map[int64]installationToken{}
	}
	a.tokens[id] = installationToken{token: out.Token, expires: out.ExpiresAt}
	return out.Token, nil
}

// Installation returns the id of the app's installation on repo (owner/name).
func (a *App) Installation(ctx context.Context, repo string) (int64, error) {
	jwt, err := a.JWT()
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := a.do(ctx, http.MethodGet, "/repos/"+repo+"/installation", "Bearer "+jwt, nil, &out); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return 0, fmt.Errorf("the GitHub App is not installed on %s", repo)
		}
		return 0, fmt.Errorf("installation for %s: %w", repo, err)
	}
	return out.ID, nil
}

// Repo is a repository the app is installed on.
type Repo struct {
	Name          string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	PushedAt      string `json:"pushed_at"`
}

// Repos lists the repositories the owner gave the app, most recently pushed
// first.
func (a *App) Repos(ctx context.Context) ([]Repo, error) {
	jwt, err := a.JWT()
	if err != nil {
		return nil, err
	}
	var insts []struct {
		ID int64 `json:"id"`
	}
	if err := a.do(ctx, http.MethodGet, "/app/installations?per_page=100", "Bearer "+jwt, nil, &insts); err != nil {
		return nil, fmt.Errorf("installations: %w", err)
	}
	var out []Repo
	for _, in := range insts {
		tok, err := a.InstallationToken(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		for page := 1; page <= 10; page++ {
			var got struct {
				Repositories []Repo `json:"repositories"`
			}
			if err := a.do(ctx, http.MethodGet, fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page), "token "+tok, nil, &got); err != nil {
				return nil, fmt.Errorf("repositories: %w", err)
			}
			out = append(out, got.Repositories...)
			if len(got.Repositories) < 100 {
				break
			}
		}
	}
	slices.SortStableFunc(out, func(x, y Repo) int { return strings.Compare(y.PushedAt, x.PushedAt) })
	return out, nil
}

// do calls the API with auth ("Bearer ..." or "token ...") and decodes the
// JSON answer into out (if not nil).
func (a *App) do(ctx context.Context, method, path, auth string, body, out any) error {
	return call(ctx, a.client(), method, a.api()+path, auth, body, out)
}

// APIError is a non-2xx answer from GitHub.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("github: %d %s", e.Status, e.Message) }

func call(ctx context.Context, hc *http.Client, method, url, auth string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "zyphron")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var m struct{ Message string }
		_ = json.Unmarshal(data, &m)
		if m.Message == "" {
			m.Message = strings.TrimSpace(string(data))
		}
		return &APIError{Status: resp.StatusCode, Message: m.Message}
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}
