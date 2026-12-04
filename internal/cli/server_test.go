package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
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

func TestNotifierFromMailSettings(t *testing.T) {
	if n, err := notifierFrom(mailSettings{}); err != nil || n != nil {
		t.Fatalf("no mail settings: %v, %v (want no notifier)", n, err)
	}
	n, err := notifierFrom(mailSettings{smtpURL: "smtp://127.0.0.1:1025", from: "ops@zyphron.test", to: "a@x.test, b@x.test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := n.Mailer.(*notify.SMTP); !ok || len(n.To) != 2 || n.To[1] != "b@x.test" || n.Kinds != nil {
		t.Fatalf("smtp notifier: %+v", n)
	}
	n, err = notifierFrom(mailSettings{resendKeyFile: "/etc/zyphron/secrets/resend.key", from: "ops@zyphron.test", to: "a@x.test",
		events: "release.rolled_back,incident.*"})
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := n.Mailer.(*notify.Resend); !ok || r.KeyFile != "/etc/zyphron/secrets/resend.key" || len(n.Kinds) != 2 {
		t.Fatalf("resend notifier: %+v", n)
	}
	for _, bad := range []mailSettings{
		{smtpURL: "smtp://h", resendKeyFile: "k", from: "f@x", to: "t@x"}, // both
		{smtpURL: "smtp://h", to: "t@x"},                                  // no from
		{smtpURL: "smtp://h", from: "f@x"},                                // no to
	} {
		if _, err := notifierFrom(bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestInitWritesMasterKeyOnce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "secrets", "master.key")
	msg, err := ensureMasterKey(p)
	if err != nil || !strings.Contains(msg, "written") {
		t.Fatalf("first: %q %v", msg, err)
	}
	before, _ := os.ReadFile(p)
	msg, err = ensureMasterKey(p)
	if err != nil || !strings.Contains(msg, "kept") {
		t.Fatalf("second: %q %v", msg, err)
	}
	if after, _ := os.ReadFile(p); string(after) != string(before) {
		t.Fatal("master key replaced")
	}
}

// --public-ip alone is the quick start: names under sslip.io resolve with no
// DNS set up. With a base domain, the IP is what custom domains must point at.
func TestBaseFromFlags(t *testing.T) {
	b, err := baseFrom("localhost", false, "203.0.113.7")
	if err != nil || b.Host("shop") != "shop.203-0-113-7.sslip.io" {
		t.Fatalf("quick start: %q, %v", b.Host("shop"), err)
	}
	b, err = baseFrom("zyphron.art", true, "203.0.113.7")
	if err != nil || b.Host("shop") != "shop.zyphron.art" || b.PublicIP.String() != "203.0.113.7" {
		t.Fatalf("base domain: %+v, %v", b, err)
	}
	if b, err = baseFrom("localhost", false, ""); err != nil || b.Host("shop") != "shop.localhost" {
		t.Fatalf("local default: %q, %v", b.Host("shop"), err)
	}
	for _, bad := range []string{"nope", "0.0.0.0", "zyphron.art"} {
		if _, err := baseFrom("zyphron.art", true, bad); err == nil {
			t.Fatalf("--public-ip %q accepted", bad)
		}
	}
}
