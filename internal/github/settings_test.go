package github

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
)

type memSecrets struct {
	mu sync.Mutex
	m  map[string][]byte
}

var errNoSecret = errors.New("no such secret")

func (s *memSecrets) PutSecret(_ context.Context, name string, sealed []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[name] = append([]byte(nil), sealed...)
	return nil
}

func (s *memSecrets) Secret(_ context.Context, name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.m[name]
	if !ok {
		return nil, errNoSecret
	}
	return b, nil
}

func testBox(t *testing.T) *secret.Box {
	t.Helper()
	p := filepath.Join(t.TempDir(), "master.key")
	if _, err := secret.Generate(p); err != nil {
		t.Fatal(err)
	}
	b, err := secret.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestManifestConversionStoresSealedKey(t *testing.T) {
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testKey)}))
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/app-manifests/c0de/conversions" || r.Header.Get("Authorization") != "" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "zyphron-test", "pem": keyPEM,
			"webhook_secret": "whsec-123", "client_id": "Iv1.x", "client_secret": "cs-456", "html_url": "https://github.com/apps/zyphron-test"})
	}))
	t.Cleanup(gh.Close)
	store := &memSecrets{m: map[string][]byte{}}
	s := &Settings{Secrets: store, Box: testBox(t), API: gh.URL}
	ctx := context.Background()

	if _, err := s.App(ctx); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("app before setup: %v", err)
	}
	creds, err := s.Convert(ctx, "c0de")
	if err != nil || creds.ID != 42 || creds.Slug != "zyphron-test" {
		t.Fatalf("convert: %+v, %v", creds, err)
	}
	if err := s.Save(ctx, creds); err != nil {
		t.Fatal(err)
	}
	sealed := store.m[secretName]
	for _, plain := range []string{"PRIVATE KEY", "whsec-123", "cs-456"} {
		if len(sealed) == 0 || bytes.Contains(sealed, []byte(plain)) {
			t.Fatalf("stored credentials contain %q in clear", plain)
		}
	}
	// A fresh Settings (a restarted server) reads them back.
	again := &Settings{Secrets: store, Box: s.Box, API: gh.URL}
	app, err := again.App(ctx)
	if err != nil || app.ID != 42 || !app.Key.Equal(testKey) || app.API != gh.URL {
		t.Fatalf("app %+v, %v", app, err)
	}
	if ws, err := again.WebhookSecret(ctx); err != nil || string(ws) != "whsec-123" {
		t.Fatalf("webhook secret %q, %v", ws, err)
	}
	if _, err := s.Convert(ctx, "../x"); err == nil || !strings.Contains(err.Error(), "code") {
		t.Fatalf("bad code: %v", err)
	}
}

func TestManifest(t *testing.T) {
	m := Manifest("https://zyphron.example.com/")
	b, _ := json.Marshal(m)
	var got struct {
		URL         string               `json:"url"`
		Redirect    string               `json:"redirect_url"`
		Hook        struct{ URL string } `json:"hook_attributes"`
		Public      bool                 `json:"public"`
		Permissions map[string]string    `json:"default_permissions"`
		Events      []string             `json:"default_events"`
	}
	_ = json.Unmarshal(b, &got)
	want := map[string]string{"contents": "read", "checks": "write", "deployments": "write", "pull_requests": "write", "metadata": "read"}
	if got.Redirect != "https://zyphron.example.com/api/github/callback" || got.Hook.URL != "https://zyphron.example.com/api/github/webhook" ||
		got.Public || len(got.Permissions) != len(want) || strings.Join(got.Events, ",") != "push,pull_request,installation,installation_repositories" {
		t.Fatalf("manifest %s", b)
	}
	for k, v := range want {
		if got.Permissions[k] != v {
			t.Fatalf("permission %s=%s, want %s", k, got.Permissions[k], v)
		}
	}
}
