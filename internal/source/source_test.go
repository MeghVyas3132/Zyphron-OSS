package source

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type entry struct {
	name, body, link string
	flag             byte
	mode             int64
}

func tarball(t *testing.T, entries ...entry) io.Reader {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.flag, Linkname: e.link, Mode: e.mode, Size: int64(len(e.body))}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			h = &tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: e.name, PAXRecords: map[string]string{"comment": "abc123"}}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

var big = Limits{MaxBytes: 1 << 20, MaxFiles: 100}

func TestFetchStripsTopDirectory(t *testing.T) {
	dir := t.TempDir()
	err := Fetch(context.Background(), tarball(t,
		entry{name: "pax_global_header", flag: tar.TypeXGlobalHeader}, // GitHub tarballs start with one
		entry{name: "me-web-abc123/", flag: tar.TypeDir, mode: 0o755},
		entry{name: "me-web-abc123/README.md", body: "hi"},
		entry{name: "me-web-abc123/bin/run", body: "#!/bin/sh", mode: 0o755},
		entry{name: "me-web-abc123/docs", flag: tar.TypeSymlink, link: "bin"}, // inside: kept
	), dir, big)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "README.md")); err != nil || string(b) != "hi" {
		t.Fatalf("README.md = %q, %v", b, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "bin", "run")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("bin/run lost its execute bit: %v %v", fi, err)
	}
	if l, err := os.Readlink(filepath.Join(dir, "docs")); err != nil || l != "bin" {
		t.Fatalf("docs link = %q, %v", l, err)
	}
}

func TestFetchRefusesTraversal(t *testing.T) {
	for _, name := range []string{"top/../../evil", "/etc/evil", "top/a/../../../evil"} {
		dir := filepath.Join(t.TempDir(), "co")
		err := Fetch(context.Background(), tarball(t, entry{name: name, body: "x"}), dir, big)
		if err == nil || !strings.Contains(err.Error(), "outside") {
			t.Fatalf("%s: err = %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "evil")); err == nil {
			t.Fatalf("%s: wrote outside the checkout", name)
		}
	}
}

func TestFetchRefusesEscapingSymlink(t *testing.T) {
	for _, link := range []string{"../../etc", "/etc/passwd", "a/../../.."} {
		dir := t.TempDir()
		err := Fetch(context.Background(), tarball(t, entry{name: "top/l", flag: tar.TypeSymlink, link: link}), dir, big)
		if err == nil || !strings.Contains(err.Error(), "outside") {
			t.Fatalf("link to %s: err = %v", link, err)
		}
	}
	// A file written through a link that leaves the checkout is refused too.
	dir := t.TempDir()
	err := Fetch(context.Background(), tarball(t,
		entry{name: "top/in", flag: tar.TypeSymlink, link: "."},
		entry{name: "top/in/../../evil", body: "x"},
	), dir, big)
	if err == nil {
		t.Fatal("wrote through a link out of the checkout")
	}
	// Each link looks inside on its own; together they leave: t -> s/../x, s -> .
	err = Fetch(context.Background(), tarball(t,
		entry{name: "top/s", flag: tar.TypeSymlink, link: "."},
		entry{name: "top/t", flag: tar.TypeSymlink, link: "s/../x"},
	), t.TempDir(), big)
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("chained links: %v", err)
	}
	if err := Fetch(context.Background(), tarball(t, entry{name: "top/h", flag: tar.TypeLink, link: "top/x"}), t.TempDir(), big); err == nil {
		t.Fatal("hard link accepted")
	}
}

func TestFetchStopsAtSizeLimit(t *testing.T) {
	err := Fetch(context.Background(), tarball(t, entry{name: "top/big", body: strings.Repeat("x", 2000)}),
		t.TempDir(), Limits{MaxBytes: 1000, MaxFiles: 10})
	if err == nil || !strings.Contains(err.Error(), "1000") {
		t.Fatalf("size: %v", err)
	}
	var many []entry
	for i := range 5 {
		many = append(many, entry{name: "top/f" + string(rune('a'+i)), body: "x"})
	}
	err = Fetch(context.Background(), tarball(t, many...), t.TempDir(), Limits{MaxBytes: 1000, MaxFiles: 3})
	if err == nil || !strings.Contains(err.Error(), "3 files") {
		t.Fatalf("files: %v", err)
	}
}

func TestFetchRefusesDevices(t *testing.T) {
	for _, f := range []byte{tar.TypeChar, tar.TypeBlock, tar.TypeFifo} {
		err := Fetch(context.Background(), tarball(t, entry{name: "top/dev", flag: f}), t.TempDir(), big)
		if err == nil || !strings.Contains(err.Error(), "not a file") {
			t.Fatalf("type %c: %v", f, err)
		}
	}
}

func TestLocalGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	gitc := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitc("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitc("add", ".")
	gitc("commit", "-q", "-m", "one")
	dir := t.TempDir()
	if err := LocalGit(context.Background(), repo, "HEAD", dir, big); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "app.txt")); string(b) != "v1" {
		t.Fatalf("app.txt = %q", b)
	}
}
