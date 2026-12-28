package mailconf

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func TestForm(t *testing.T) {
	ok := Form{From: "Zyphron <ops@example.com>", To: "a@example.com, b@example.com", Server: "smtp.example.com", User: "u@example.com", Password: "p@ss/w:rd"}
	s, err := ok.Settings()
	if err != nil || s.SMTPURL != "smtps://u%40example.com:p%40ss%2Fw%3Ard@smtp.example.com:465" || len(s.To) != 2 || s.Via() != "smtp.example.com" {
		t.Fatalf("%+v %v", s, err)
	}
	ok.Server = "smtp.example.com:587"
	if s, err = ok.Settings(); err != nil || !strings.HasPrefix(s.SMTPURL, "smtp://") {
		t.Fatalf("%+v %v", s, err)
	}
	for name, f := range map[string]Form{
		"no sender": {To: "a@example.com", Server: "x"}, "nobody": {From: "a@example.com", Server: "x"},
		"no way": {From: "a@example.com", To: "a@example.com"}, "both": {From: "a@example.com", To: "a@example.com", Server: "x", ResendKey: "k"},
		"a url": {From: "a@example.com", To: "a@example.com", Server: "https://x"}, "bad address": {From: "a@example.com", To: "bob", ResendKey: "k"},
	} {
		if _, err := f.Settings(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

type memory map[string][]byte

func (m memory) PutSecret(_ context.Context, n string, b []byte) error { m[n] = b; return nil }
func (m memory) Secret(_ context.Context, n string) ([]byte, error) {
	if b, ok := m[n]; ok {
		return b, nil
	}
	return nil, compile.ErrNotFound
}

func TestStoreAndKeeper(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "master.key")
	if _, err := secret.Generate(key); err != nil {
		t.Fatal(err)
	}
	box, err := secret.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	ctx, m := t.Context(), memory{}
	st := &Store{Secrets: m, Box: box}
	if s, err := st.Get(ctx); s != nil || err != nil {
		t.Fatal(s, err)
	}
	want := Settings{From: "a@example.com", To: []string{"b@example.com"}, ResendKey: "topsecret"}
	if err := st.Put(ctx, &want); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(m[slot], []byte("topsecret")) {
		t.Fatal("stored in the clear")
	}
	s, err := (&Store{Secrets: m, Box: box}).Get(ctx) // after a restart
	if err != nil || s == nil || s.ResendKey != "topsecret" || s.Rev == "" {
		t.Fatalf("%+v %v", s, err)
	}
	k := &Keeper{Path: filepath.Join(dir, "agent", "email"), Key: key}
	if err := k.Sync(*s); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(k.Path); len(b) == 0 || bytes.Contains(b, []byte("topsecret")) {
		t.Fatal("kept in the clear, or not at all")
	}
	k = &Keeper{Path: k.Path, Key: key}
	if err := k.load(); err != nil || k.now.ResendKey != "topsecret" {
		t.Fatalf("%+v %v", k.now, err)
	}
	if err := st.Put(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if s, err := (&Store{Secrets: m, Box: box}).Get(ctx); s != nil || err != nil {
		t.Fatal(s, err)
	}
	if err := k.Sync(Settings{}); err != nil || k.now.From != "" {
		t.Fatalf("%+v %v", k.now, err)
	}
	host := Settings{From: "host@example.com"}
	st.OnHost = &host
	if s, _ := st.Get(ctx); s.From != "host@example.com" {
		t.Fatal("the settings file wins")
	}
}
