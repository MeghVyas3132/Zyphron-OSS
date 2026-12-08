package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchive(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shop")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"docker-compose.yml", "docker-compose.override.yml", "compose.yaml", ".env", "Caddyfile"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	moved, err := Archive(dir, "shop", now)
	if err != nil {
		t.Fatal(err)
	}
	if moved != dir+".migrated-20261208" {
		t.Fatalf("moved to %s", moved)
	}
	// Compose finds no project in either place.
	for _, f := range []string{"docker-compose.yml", "docker-compose.override.yml", "compose.yaml"} {
		if _, err := os.Stat(filepath.Join(moved, f)); err == nil {
			t.Errorf("%s still usable in the archive", f)
		}
		if _, err := os.Stat(filepath.Join(moved, f+".migrated")); err != nil {
			t.Errorf("%s not kept: %v", f, err)
		}
	}
	for _, f := range []string{".env", "Caddyfile"} {
		if _, err := os.Stat(filepath.Join(moved, f)); err != nil {
			t.Errorf("%s not kept as it was: %v", f, err)
		}
	}
	readme, err := os.ReadFile(filepath.Join(dir, "README"))
	if err != nil || !strings.Contains(string(readme), "Zyphron") || !strings.Contains(string(readme), moved) {
		t.Fatalf("README at the old place: %v %s", err, readme)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("old place holds %d entries", len(entries))
	}
	// A second archive the same day does not overwrite the first.
	if _, err := Archive(dir, "shop", now); err == nil {
		t.Fatal("archived over an existing archive")
	}
	if _, err := Archive(filepath.Join(t.TempDir(), "none"), "x", now); err == nil {
		t.Fatal("archived a missing directory")
	}
}

// Never a home directory, the root, or a directory with no compose file.
func TestArchiveRefusesWrongDirectories(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, "docker-compose.yml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Archive(home, "p", now); err == nil {
		t.Fatal("archived a home directory")
	}
	if _, err := Archive("/", "p", now); err == nil {
		t.Fatal("archived /")
	}
	plain := t.TempDir()
	if _, err := Archive(plain, "p", now); err == nil {
		t.Fatal("archived a directory with no compose file")
	}
}
