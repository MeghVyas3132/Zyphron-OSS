package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDBURLWithPasswordFile(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("s3cr/t@x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := dbURL("postgres://zyphron@127.0.0.1:5433/zyphron?sslmode=disable", pw)
	if err != nil {
		t.Fatal(err)
	}
	want := "postgres://zyphron:s3cr%2Ft%40x@127.0.0.1:5433/zyphron?sslmode=disable" //nolint:gosec // test fixture
	if got != want {
		t.Fatalf("dbURL = %s, want %s", got, want)
	}
	if got, _ := dbURL("postgres://a:b@h/d", ""); got != "postgres://a:b@h/d" { //nolint:gosec // test fixture
		t.Fatalf("no password file changed the URL: %s", got)
	}
	if _, err := dbURL("postgres://a@h/d", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing password file accepted")
	}
}

func TestWriteSecretFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agent.token")
	if err := writeSecret(p, "zy_agent_x"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	st, _ := os.Stat(p)
	if strings.TrimSpace(string(b)) != "zy_agent_x" || st.Mode().Perm() != 0o600 {
		t.Fatalf("content %q mode %v", b, st.Mode().Perm())
	}
	if err := writeSecret(p, "other"); err == nil {
		t.Fatal("overwrote an existing token file")
	}
}

func TestAllocatableFromMeminfo(t *testing.T) {
	meminfo := "MemTotal:       24576000 kB\nMemFree:         1000000 kB\n"
	if got := allocatableFrom(meminfo, 2048); got != 24000-2048 {
		t.Fatalf("allocatable = %d, want %d", got, 24000-2048)
	}
	if got := allocatableFrom("garbage", 2048); got != 0 {
		t.Fatalf("unparsable meminfo should disable admission, got %d", got)
	}
}
