package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var testKey = func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}()

func TestJWTClaims(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	a := &App{ID: 42, Key: testKey, Now: func() time.Time { return now }}
	tok, err := a.JWT()
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", tok)
	}
	var head struct{ Alg, Typ string }
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	decodePart(t, parts[0], &head)
	decodePart(t, parts[1], &claims)
	if head.Alg != "RS256" || head.Typ != "JWT" {
		t.Fatalf("header %+v", head)
	}
	if claims.Iss != "42" || claims.Iat != now.Unix()-60 || claims.Exp != claims.Iat+600 {
		t.Fatalf("claims %+v", claims)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testKey.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
}

func decodePart(t *testing.T, part string, v any) {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func TestInstallationTokenCached(t *testing.T) {
	var issued atomic.Int32
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/app/installations/7/access_tokens" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			t.Errorf("unexpected %s %s %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := issued.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token":"ghs_%d","expires_at":%q}`, n, now.Add(time.Hour).Format(time.RFC3339))
	}))
	t.Cleanup(gh.Close)
	clock := now
	a := &App{ID: 42, Key: testKey, API: gh.URL, Now: func() time.Time { return clock }}
	ctx := context.Background()
	for range 3 {
		if tok, err := a.InstallationToken(ctx, 7); err != nil || tok != "ghs_1" {
			t.Fatalf("token %q, %v", tok, err)
		}
	}
	clock = now.Add(54 * time.Minute) // 6 minutes left: still cached
	if tok, _ := a.InstallationToken(ctx, 7); tok != "ghs_1" {
		t.Fatalf("token %q renewed too early", tok)
	}
	clock = now.Add(56 * time.Minute) // 4 minutes left: renewed
	if tok, _ := a.InstallationToken(ctx, 7); tok != "ghs_2" {
		t.Fatalf("token %q not renewed 5 minutes before expiry", tok)
	}
	if issued.Load() != 2 {
		t.Fatalf("issued %d tokens", issued.Load())
	}
}
