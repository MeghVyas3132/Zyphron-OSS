package explain

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	for in, secret := range map[string]string{
		`DATABASE_URL=postgres://app:hunter2@db:5432/x`:                   "hunter2",
		`login failed password="correct horse" for bob`:                   "correct horse",
		`{"api_key":"abc123","n":1}`:                                      "abc123",
		`Authorization: Bearer abc.def-ghi`:                               "abc.def-ghi",
		`Cookie: sid=abcdef; theme=dark`:                                  "abcdef",
		`GET /reset?token=xyz987&lang=en 200`:                             "xyz987",
		`jwt eyJhbGciOi.eyJzdWIi.c2ln`:                                    "eyJzdWIi",
		`push with ghp_16C7e42F292c69 failed`:                             "16C7e42F",
		`key gsk_abcdef123`:                                               "abcdef123",
		"-----BEGIN PRIVATE KEY-----\nMIIabc\n-----END PRIVATE KEY-----":  "MIIabc",
		`mail to jane.doe+x@mail.example.com bounced`:                     "jane.doe",
		`203.0.113.9 - - "GET / HTTP/1.1"`:                                "203.0.113.9",
		`from 2001:db8:1:2:3:4:5:6 and 2001:db8::7`:                       "2001:db8",
		`id 3f2504e0-4f89-11d3-9a0c-0305e82c3301 of a visitor`:            "4f89",
		`hash 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0`: "9f86d081",
	} {
		if got := Redact(in); strings.Contains(got, secret) {
			t.Errorf("%q -> %q", in, got)
		}
	}
	for _, keep := range []string{`2026-12-28T10:15:30Z shop/web out of memory at 256 MB`, `GET /products 500 in 1200ms`, `exit code 137, restarted 3 times`,
		`adopted container storefront-storefront-prometheus-1 is stopped`} {
		if got := Redact(keep); got != keep {
			t.Errorf("%q -> %q", keep, got)
		}
	}
}

func TestCheck(t *testing.T) {
	if s, err := (Settings{Key: "k"}).Check(); err != nil || s.Provider != "groq" || s.Model == "" {
		t.Fatal(s, err)
	}
	if _, err := (Settings{Provider: "ollama", Model: "llama"}).Check(); err != nil {
		t.Fatal(err)
	}
	for _, s := range []Settings{{}, {Provider: "openai", Key: "k"}, {Provider: "custom", Model: "m"}, {Provider: "http://169.254.169.254", Model: "m", Key: "k"}} {
		if _, err := s.Check(); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
	t.Setenv(CustomEnv, "http://127.0.0.1:9/v1")
	if _, err := (Settings{Provider: "custom", Model: "m"}).Check(); err != nil {
		t.Fatal(err)
	}
}

func TestAsk(t *testing.T) {
	var got struct {
		Messages []struct{ Role, Content string }
		Tools    []any
	}
	status, reply := http.StatusOK, `{"choices":[{"message":{"content":" It ran out of memory. "}}]}`
	elsewhere := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			elsewhere = true
			return
		}
		if r.Header.Get("Authorization") != "Bearer k" || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("%s %v", r.URL, r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer srv.Close()
	t.Setenv(CustomEnv, srv.URL+"/v1/")
	s := Settings{Provider: "custom", Model: "m", Key: "k"}
	a, err := s.Ask(t.Context(), "web: password=hunter2 "+strings.Repeat("é", maxFacts), "", "why?")
	if err != nil || a != "It ran out of memory." {
		t.Fatal(a, err)
	}
	if len(got.Messages) != 2 || got.Tools != nil || strings.Contains(got.Messages[1].Content, "hunter2") || len(got.Messages[1].Content) > maxFacts+200 {
		t.Fatalf("%d messages, tools %v", len(got.Messages), got.Tools)
	}
	for code, want := range map[int]string{401: "refuses the API key", 429: "try again", 500: "overloaded", 302: "302", 200: "no answer"} {
		status, reply = code, `{"error":{"message":"overloaded"}}`
		if _, err := s.Ask(t.Context(), "", "", "why?"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%d: %v", code, err)
		}
	}
	if elsewhere {
		t.Fatal("followed a redirect with the key")
	}
}

func TestRedactOddForms(t *testing.T) {
	for _, s := range []string{"Cookie: theme=dark; connect.sid=hunter2", "DB_PASS=hunter2", "SMTP_PASS: hunter2", "Authorization: Token hunter2",
		`{\"password\":\"hunter2\"}`, "postgres://app:p@hunter2@db/shop", `{"db_password": "a hunter2"}`, "set-cookie: hunter2"} {
		if got := Redact(s); strings.Contains(got, "hunter2") {
			t.Errorf("%s -> %s", s, got)
		}
	}
	for _, s := range []string{"GET /compass 200", "3 tests passed", "container shop-web-1 restarted"} {
		if got := Redact(s); got != s {
			t.Errorf("%s -> %s", s, got)
		}
	}
}
