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
	b, err = baseFrom("zyphron.example", true, "203.0.113.7")
	if err != nil || b.Host("shop") != "shop.zyphron.example" || b.PublicIP.String() != "203.0.113.7" {
		t.Fatalf("base domain: %+v, %v", b, err)
	}
	if b, err = baseFrom("localhost", false, ""); err != nil || b.Host("shop") != "shop.localhost" {
		t.Fatalf("local default: %q, %v", b.Host("shop"), err)
	}
	// Dual stack: every address counts when verifying a custom domain.
	b, err = baseFrom("zyphron.example", true, "203.0.113.7, 2001:db8::7")
	if err != nil || b.PublicIP.String() != "203.0.113.7" || len(b.OtherIPs) != 1 || b.OtherIPs[0].String() != "2001:db8::7" {
		t.Fatalf("two addresses: %+v, %v", b, err)
	}
	if ips := b.PublicIPs(); len(ips) != 2 {
		t.Fatalf("PublicIPs %v", ips)
	}
	for _, bad := range []string{"nope", "0.0.0.0", "zyphron.example", "203.0.113.7,nope"} {
		if _, err := baseFrom("zyphron.example", true, bad); err == nil {
			t.Fatalf("--public-ip %q accepted", bad)
		}
	}
}

func TestInstallSettings(t *testing.T) {
	kv, err := installSettings("lite", "Zyphron.Example.", false, "")
	if err != nil || kv["ZYPHRON_PROFILE"] != "lite" || kv["ZYPHRON_DOMAIN"] != "zyphron.example" {
		t.Fatalf("base domain: %v %v", kv, err)
	}
	kv, err = installSettings("full", "", true, "203.0.113.7")
	if err != nil || kv["ZYPHRON_PUBLIC_IP"] != "203.0.113.7" || kv["ZYPHRON_DOMAIN"] != "" {
		t.Fatalf("quick start: %v %v", kv, err)
	}
	if _, ok := kv["ZYPHRON_DOMAIN"]; !ok {
		t.Fatal("quick start must clear an older ZYPHRON_DOMAIN")
	}
	for _, c := range []struct {
		profile, domain string
		quick           bool
		ip, want        string
	}{
		{"huge", "", false, "", "--profile"},
		{"full", "a.example", true, "203.0.113.7", "either"},
		{"full", "", true, "", "--public-ip"},
		{"full", "", true, "not-an-ip", "--public-ip"},
		{"full", "-bad-.example", false, "", "--base-domain"},
	} {
		if _, err := installSettings(c.profile, c.domain, c.quick, c.ip); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	// Only the profile: nothing about naming changes.
	if kv, err := installSettings("full", "", false, ""); err != nil || len(kv) != 1 {
		t.Fatalf("profile only: %v %v", kv, err)
	}
}

func TestSetEnvFileKeepsOtherLines(t *testing.T) {
	f := filepath.Join(t.TempDir(), "zyphron.env")
	_ = os.WriteFile(f, []byte("# settings\nZYPHRON_MAIL_TO=a@example.com\nZYPHRON_PROFILE=full\nZYPHRON_DOMAIN=old.example\n"), 0o600)
	if err := setEnvFile(f, map[string]string{"ZYPHRON_PROFILE": "lite", "ZYPHRON_DOMAIN": "", "ZYPHRON_PUBLIC_IP": "203.0.113.7"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(f)
	want := "# settings\nZYPHRON_MAIL_TO=a@example.com\nZYPHRON_PROFILE=lite\nZYPHRON_PUBLIC_IP=203.0.113.7\n"
	if string(b) != want {
		t.Fatalf("got\n%s\nwant\n%s", b, want)
	}
	if st, _ := os.Stat(f); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	g := filepath.Join(t.TempDir(), "new.env")
	if err := setEnvFile(g, map[string]string{"ZYPHRON_PROFILE": "full"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(g); string(b) != "ZYPHRON_PROFILE=full\n" {
		t.Fatalf("new file: %q", b)
	}
}

// init records its settings before it needs the database.
func TestInitWritesSettings(t *testing.T) {
	f := filepath.Join(t.TempDir(), "zyphron.env")
	_, err := run(t, "server", "init", "--db", "postgres://zyphron@127.0.0.1:1/zyphron?sslmode=disable&connect_timeout=1",
		"--profile", "lite", "--quick-start", "--public-ip", "203.0.113.7", "--env-file", f)
	if err == nil {
		t.Fatal("init without a database succeeded")
	}
	if b, _ := os.ReadFile(f); string(b) != "ZYPHRON_PROFILE=lite\nZYPHRON_PUBLIC_IP=203.0.113.7\n" {
		t.Fatalf("env file %q", b)
	}
	// As the installer's next steps say it, without --profile: its choice stays.
	_, _ = run(t, "server", "init", "--db", "postgres://zyphron@127.0.0.1:1/zyphron?sslmode=disable&connect_timeout=1",
		"--base-domain", "zyphron.example", "--env-file", f)
	if b, _ := os.ReadFile(f); string(b) != "ZYPHRON_PROFILE=lite\nZYPHRON_PUBLIC_IP=203.0.113.7\nZYPHRON_DOMAIN=zyphron.example\n" {
		t.Fatalf("env file %q", b)
	}
	if _, err := run(t, "server", "init", "--quick-start", "--env-file", f); err == nil || !strings.Contains(err.Error(), "--public-ip") {
		t.Fatalf("quick start without ip: %v", err)
	}
}

func TestInstallSettingsDualStack(t *testing.T) {
	kv, err := installSettings("full", "zyphron.example", false, "203.0.113.7, 2001:db8::7")
	if err != nil || kv["ZYPHRON_PUBLIC_IP"] != "203.0.113.7,2001:db8::7" {
		t.Fatalf("%v, %v", kv, err)
	}
}

// The passkey link must open on the dashboard's own address, or the passkey
// made there never works: settings come from the install's files, as the unit's do.
func TestDashboardAddressFromInstallSettings(t *testing.T) {
	for _, k := range []string{"ZYPHRON_DOMAIN", "ZYPHRON_PUBLIC_IP", "ZYPHRON_DASHBOARD_URL"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	install, server, none := filepath.Join(dir, "zyphron.env"), filepath.Join(dir, "server.env"), filepath.Join(dir, "none")
	_ = os.WriteFile(install, []byte("ZYPHRON_DOMAIN=old.example\nZYPHRON_PUBLIC_IP=203.0.113.7\n"), 0o600)
	_ = os.WriteFile(server, []byte("ZYPHRON_DOMAIN=zyphron.example\n"), 0o600)
	ipOnly := filepath.Join(dir, "ip.env")
	_ = os.WriteFile(ipOnly, []byte("ZYPHRON_PUBLIC_IP=203.0.113.7\n"), 0o600)
	for _, c := range []struct {
		given string
		files []string
		want  string
	}{
		{"", []string{install, server}, "https://zyphron.example"},
		{"https://ops.example/", []string{install, server}, "https://ops.example"},
		{"", []string{ipOnly, none}, "https://zyphron.203-0-113-7.sslip.io"},
		{"", []string{none}, "http://localhost:7800"},
	} {
		if got, err := dashboardFrom(c.given, "127.0.0.1:7800", c.files...); err != nil || got != c.want {
			t.Errorf("%q %v: %q %v, want %q", c.given, c.files, got, err, c.want)
		}
	}
}

func TestPublicHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://Zyphron.example": "zyphron.example", "https://ops.example.com/": "ops.example.com",
		"http://localhost:7800": "", "https://ops.example.com:8443": "", "": "",
	} {
		if got := publicHost(in); got != want {
			t.Errorf("publicHost(%q) = %q, want %q", in, got, want)
		}
	}
}
