package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ErrNotSetUp: no GitHub App has been created for this server yet.
var ErrNotSetUp = errors.New("the GitHub App is not set up (run zyphron github setup)")

// secretName is where the app's credentials are stored, sealed.
const secretName = "github.app" //nolint:gosec // the name of the slot, not a credential

// Credentials are what GitHub returns when an app is created from the manifest.
type Credentials struct {
	ID            int64  `json:"id"`
	Slug          string `json:"slug"`
	PEM           string `json:"pem"`
	WebhookSecret string `json:"webhook_secret"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	HTMLURL       string `json:"html_url"`
}

// SecretStore keeps sealed secrets (the database).
type SecretStore interface {
	PutSecret(ctx context.Context, name string, sealed []byte) error
	Secret(ctx context.Context, name string) ([]byte, error)
}

// Sealer seals secrets at rest (secret.Box).
type Sealer interface {
	Seal(plain []byte) ([]byte, error)
	Open(sealed []byte) ([]byte, error)
}

// Settings is the server's GitHub App: created once through the manifest
// flow, stored sealed, loaded on first use.
type Settings struct {
	Secrets SecretStore
	Box     Sealer
	API     string       // default DefaultAPI
	HTTP    *http.Client // default: 30 s timeout

	mu    sync.Mutex
	creds *Credentials
	app   *App
}

// Manifest is the app GitHub creates for a server reachable at publicURL.
func Manifest(publicURL string) map[string]any {
	base := strings.TrimRight(publicURL, "/")
	return map[string]any{
		"name":         "Zyphron",
		"url":          base,
		"redirect_url": base + "/api/github/callback",
		"public":       false,
		"hook_attributes": map[string]any{
			"url":    base + "/api/github/webhook",
			"active": true,
		},
		"default_permissions": map[string]string{
			"contents":      "read",
			"checks":        "write",
			"deployments":   "write",
			"pull_requests": "write",
			"metadata":      "read",
		},
		"default_events": []string{"push", "pull_request", "installation", "installation_repositories"},
	}
}

var codeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// Convert exchanges the code GitHub hands back after the app is created for
// the app's credentials.
func (s *Settings) Convert(ctx context.Context, code string) (Credentials, error) {
	if !codeRe.MatchString(code) {
		return Credentials{}, errors.New("invalid manifest code")
	}
	var c Credentials
	if err := call(ctx, s.client(), http.MethodPost, s.api()+"/app-manifests/"+code+"/conversions", "", nil, &c); err != nil {
		return Credentials{}, fmt.Errorf("manifest conversion: %w", err)
	}
	if c.ID == 0 || c.PEM == "" || c.WebhookSecret == "" {
		return Credentials{}, errors.New("manifest conversion: incomplete answer from GitHub")
	}
	if _, err := ParseKey([]byte(c.PEM)); err != nil {
		return Credentials{}, err
	}
	return c, nil
}

// Save stores the credentials sealed and makes them the current app.
func (s *Settings) Save(ctx context.Context, c Credentials) error {
	plain, err := json.Marshal(c) //nolint:gosec // marshalled only to be sealed below
	if err != nil {
		return err
	}
	sealed, err := s.Box.Seal(plain)
	if err != nil {
		return err
	}
	if err := s.Secrets.PutSecret(ctx, secretName, sealed); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creds, s.app = nil, nil // reloaded on next use
	return nil
}

func (s *Settings) load(ctx context.Context) (*Credentials, *App, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.app != nil {
		return s.creds, s.app, nil
	}
	if s.Secrets == nil || s.Box == nil {
		return nil, nil, ErrNotSetUp
	}
	sealed, err := s.Secrets.Secret(ctx, secretName)
	if err != nil {
		// The database answers "not found" for an app never set up.
		return nil, nil, fmt.Errorf("%w (%v)", ErrNotSetUp, err)
	}
	plain, err := s.Box.Open(sealed)
	if err != nil {
		return nil, nil, fmt.Errorf("github app credentials: %w", err)
	}
	var c Credentials
	if err := json.Unmarshal(plain, &c); err != nil {
		return nil, nil, fmt.Errorf("github app credentials: %w", err)
	}
	key, err := ParseKey([]byte(c.PEM))
	if err != nil {
		return nil, nil, err
	}
	s.creds, s.app = &c, &App{ID: c.ID, Key: key, API: s.API, HTTP: s.HTTP}
	return s.creds, s.app, nil
}

// App returns the app, or ErrNotSetUp.
func (s *Settings) App(ctx context.Context) (*App, error) {
	_, a, err := s.load(ctx)
	return a, err
}

// Repos lists the repositories the app is installed on.
func (s *Settings) Repos(ctx context.Context) ([]Repo, error) {
	a, err := s.App(ctx)
	if err != nil {
		return nil, err
	}
	return a.Repos(ctx)
}

// Credentials returns the stored app's credentials, or ErrNotSetUp.
func (s *Settings) Credentials(ctx context.Context) (Credentials, error) {
	c, _, err := s.load(ctx)
	if err != nil {
		return Credentials{}, err
	}
	return *c, nil
}

// WebhookSecret returns the secret GitHub signs deliveries with.
func (s *Settings) WebhookSecret(ctx context.Context) ([]byte, error) {
	c, _, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	return []byte(c.WebhookSecret), nil
}

func (s *Settings) api() string {
	if s.API != "" {
		return strings.TrimRight(s.API, "/")
	}
	return DefaultAPI
}

func (s *Settings) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}
