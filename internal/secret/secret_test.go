package secret

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newKey(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "master.key")
	if created, err := Generate(p); err != nil || !created {
		t.Fatalf("generate: %v %v", created, err)
	}
	return p
}

func TestSealOpenRoundTrip(t *testing.T) {
	b, err := Load(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("-----BEGIN RSA PRIVATE KEY-----\nabc\n")
	s1, err := b.Seal(plain)
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := b.Seal(plain)
	if bytes.Equal(s1, s2) {
		t.Fatal("two seals of the same plaintext are identical (nonce reused)")
	}
	if bytes.Contains(s1, []byte("PRIVATE KEY")) {
		t.Fatal("plaintext visible in sealed bytes")
	}
	got, err := b.Open(s1)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open: %q %v", got, err)
	}
}

func TestOpenRejectsTamperedOrWrongKey(t *testing.T) {
	a, _ := Load(newKey(t))
	other, _ := Load(newKey(t))
	s, _ := a.Seal([]byte("webhook-secret"))
	bad := bytes.Clone(s)
	bad[len(bad)-1] ^= 1
	if _, err := a.Open(bad); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
	if _, err := other.Open(s); err == nil || !strings.Contains(err.Error(), "different key") {
		t.Fatalf("wrong key: %v", err)
	}
	if _, err := a.Open(s[:5]); err == nil {
		t.Fatal("truncated input opened")
	}
}

func TestLoadRefusesWorldReadableKey(t *testing.T) {
	p := newKey(t)
	if err := os.Chmod(p, 0o644); err != nil { //nolint:gosec // the test needs a world-readable key
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("world-readable key accepted: %v", err)
	}
	_ = os.Chmod(p, 0o600)
	_ = os.WriteFile(p, []byte("short\n"), 0o600)
	if _, err := Load(p); err == nil {
		t.Fatal("malformed key accepted")
	}
}

func TestGenerateKeepsExistingKey(t *testing.T) {
	p := newKey(t)
	before, _ := os.ReadFile(p)
	created, err := Generate(p)
	if err != nil || created {
		t.Fatalf("second generate: created=%v err=%v", created, err)
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Fatal("existing master key overwritten: every sealed secret would be lost")
	}
}
