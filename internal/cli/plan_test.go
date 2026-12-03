package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanApplySendsFileWithOwnerToken(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + r.Header.Get("Authorization") + " " + string(b)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"revision":12}`))
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(f, []byte(`{"containers":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	root := NewRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"plan", "apply", "-f", f, "--server", srv.URL, "--token", "zy_owner_x"})
	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got != `PUT /v1/plan Bearer zy_owner_x {"containers":[]}` {
		t.Fatalf("request = %q", got)
	}
	if !strings.Contains(out.String(), "revision 12") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestPlanApplyShowsServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"route 0: invalid host"}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "plan.json")
	_ = os.WriteFile(f, []byte(`{}`), 0o600)
	root := NewRoot()
	root.SetArgs([]string{"plan", "apply", "-f", f, "--server", srv.URL, "--token", "t"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "invalid host") {
		t.Fatalf("want server error, got %v", err)
	}
}
