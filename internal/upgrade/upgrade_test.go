package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// archive is a GoReleaser-shaped tar.gz holding binary as "zyphron".
func archive(t *testing.T, binary string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{"LICENSE": "Apache-2.0", "zyphron": binary, "deploy/system.yaml": "networks: []"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

type release struct {
	files    map[string][]byte
	truncate string // file served half and then cut
}

func (r *release) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	name := strings.TrimPrefix(req.URL.Path, "/v0.2.0/")
	b, ok := r.files[name]
	if !ok {
		http.NotFound(w, req)
		return
	}
	if name == r.truncate {
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		_, _ = w.Write(b[:len(b)/2])
		panic(http.ErrAbortHandler) // the connection drops mid-body
	}
	_, _ = w.Write(b)
}

type rig struct {
	u        *Upgrader
	rel      *release
	bin      string
	before   time.Time
	restarts int
}

const arc = "zyphron_0.2.0_linux_arm64.tar.gz"

func newRig(t *testing.T) *rig {
	t.Helper()
	a := archive(t, "new-binary")
	sum := sha256.Sum256(a)
	r := &rig{rel: &release{files: map[string][]byte{
		arc:                           a,
		"checksums.txt":               []byte(hex.EncodeToString(sum[:]) + "  " + arc + "\nabc  other.tar.gz\n"),
		"checksums.txt.sigstore.json": []byte(`{"bundle":true}`),
	}}}
	srv := httptest.NewServer(r.rel)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	r.bin = filepath.Join(dir, "zyphron")
	if err := os.WriteFile(r.bin, []byte("old-binary"), 0o755); err != nil { //nolint:gosec // an executable
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(r.bin, old, old)
	fi, _ := os.Stat(r.bin)
	r.before = fi.ModTime()
	r.u = &Upgrader{BaseURL: srv.URL, Binary: r.bin, OS: "linux", Arch: "arm64", HTTP: srv.Client(),
		Restart: func(context.Context) error { r.restarts++; return nil }}
	return r
}

func (r *rig) binary(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(r.bin)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (r *rig) untouched(t *testing.T) {
	t.Helper()
	fi, err := os.Stat(r.bin)
	if err != nil || r.binary(t) != "old-binary" || !fi.ModTime().Equal(r.before) {
		t.Fatalf("binary changed: %q", r.binary(t))
	}
	entries, _ := os.ReadDir(filepath.Dir(r.bin))
	if len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
	if r.restarts != 0 {
		t.Fatal("restarted")
	}
}

func TestUpgradeSwapsAndKeepsPrev(t *testing.T) {
	r := newRig(t)
	if err := r.u.Run(context.Background(), "v0.2.0"); err != nil {
		t.Fatal(err)
	}
	prev, _ := os.ReadFile(r.bin + ".prev")
	fi, _ := os.Stat(r.bin)
	if r.binary(t) != "new-binary" || string(prev) != "old-binary" || fi.Mode().Perm() != 0o755 || r.restarts != 1 {
		t.Fatalf("binary %q, prev %q, mode %v, restarts %d", r.binary(t), prev, fi.Mode(), r.restarts)
	}
}

func TestTamperedArchiveLeavesBinary(t *testing.T) {
	r := newRig(t)
	r.rel.files[arc] = archive(t, "evil-binary")
	err := r.u.Run(context.Background(), "0.2.0")
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("tampered archive: %v", err)
	}
	r.untouched(t)
}

func TestMissingChecksumRefused(t *testing.T) {
	r := newRig(t)
	r.rel.files["checksums.txt"] = []byte("abc  other.tar.gz\n")
	if err := r.u.Run(context.Background(), "0.2.0"); err == nil || !strings.Contains(err.Error(), arc) {
		t.Fatalf("no checksum line: %v", err)
	}
	r.untouched(t)
	delete(r.rel.files, "checksums.txt")
	if err := r.u.Run(context.Background(), "0.2.0"); err == nil {
		t.Fatal("no checksums.txt accepted")
	}
	r.untouched(t)
}

func TestRequireSignatureWithoutCosignRefused(t *testing.T) {
	r := newRig(t)
	r.u.RequireSignature = true // and no Verify: cosign is not installed
	if err := r.u.Run(context.Background(), "0.2.0"); err == nil || !strings.Contains(err.Error(), "cosign") {
		t.Fatalf("%v", err)
	}
	r.untouched(t)
	// A signature that does not verify is refused too.
	r.u.Verify = func(context.Context, Build, []byte, []byte) error { return errors.New("bad signature") }
	if err := r.u.Run(context.Background(), "0.2.0"); err == nil || !strings.Contains(err.Error(), "bad signature") {
		t.Fatalf("%v", err)
	}
	r.untouched(t)
}

func TestInterruptedDownloadLeavesBinary(t *testing.T) {
	r := newRig(t)
	r.rel.truncate = arc
	if err := r.u.Run(context.Background(), "0.2.0"); err == nil {
		t.Fatal("a cut download installed")
	}
	r.untouched(t)
}

func TestRestartFailureKeepsNewBinaryAndSaysHowToRollBack(t *testing.T) {
	r := newRig(t)
	r.u.Restart = func(context.Context) error { return errors.New("unit not found") }
	err := r.u.Run(context.Background(), "0.2.0")
	if err == nil || !strings.Contains(err.Error(), "unit not found") || !strings.Contains(err.Error(), r.bin+".prev") {
		t.Fatalf("%v", err)
	}
	if r.binary(t) != "new-binary" {
		t.Fatal("new binary not kept")
	}
}

// An older release (a rollback to a version with a known hole) is refused
// unless asked for by name; the binary is untouched.
func TestDowngradeRefused(t *testing.T) {
	r := newRig(t)
	r.u.Current = "v0.3.1"
	err := r.u.Run(context.Background(), "v0.2.0")
	if err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("downgrade: %v", err)
	}
	r.untouched(t)
	r.u.AllowDowngrade = true
	if err := r.u.Run(context.Background(), "v0.2.0"); err != nil {
		t.Fatal(err)
	}
}

func TestNewerThanDevAndSameAllowed(t *testing.T) {
	for _, cur := range []string{"", "dev", "v0.1.9", "v0.2.0-rc.1", "v0.2.0"} {
		if Older("0.2.0", cur) {
			t.Errorf("0.2.0 counted older than %q", cur)
		}
	}
	for _, cur := range []string{"v0.2.1", "0.10.0", "v1.0.0"} {
		if !Older("0.2.0", cur) {
			t.Errorf("0.2.0 not older than %q", cur)
		}
	}
}

// The version that runs, installed again, must not push the one to go back to
// out, and there is a binary at every moment.
func TestSwapKeepsTheOneToGoBackTo(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "zyphron")
	u := &Upgrader{Binary: bin}
	if err := os.WriteFile(bin, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"two", "two"} {
		if err := u.swap([]byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	now, _ := os.ReadFile(bin) //nolint:gosec // a test's own file
	prev, _ := os.ReadFile(bin + ".prev")
	if string(now) != "two" || string(prev) != "one" {
		t.Fatalf("%s, %s", now, prev)
	}
}
