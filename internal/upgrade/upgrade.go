// Package upgrade replaces the zyphron binary with a released one: checksum
// (and, with cosign, signature) checked before anything on disk changes, the
// old binary kept as zyphron.prev, then the agent and the server restarted.
package upgrade

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is where releases are downloaded from.
const DefaultBaseURL = "https://github.com/MeghVyas3132/Zyphron-OSS/releases/download"

const maxArchive = 200 << 20

// Upgrader installs a release of the zyphron binary.
type Upgrader struct {
	BaseURL string // releases at <BaseURL>/v<version>/<file>
	Binary  string // e.g. /usr/local/bin/zyphron
	OS      string // default: this machine's
	Arch    string
	HTTP    *http.Client
	API     string // GitHub's list of releases (tests)
	// Verify checks the signature bundle of checksums.txt (cosign). Nil: not
	// checked, unless RequireSignature, which then refuses.
	Verify           func(ctx context.Context, b Build, checksums, bundle []byte) error
	RequireSignature bool
	Restart          func(ctx context.Context) error
	// Current is the running version ("" or "dev": unknown). An older release
	// is refused unless AllowDowngrade: going back can reopen a fixed hole.
	Current        string
	AllowDowngrade bool
}

// Run installs version (with or without its leading v).
func (u *Upgrader) Run(ctx context.Context, version string) error {
	v := strings.TrimPrefix(version, "v")
	b := Build{Version: v, Dir: "v" + v}
	if strings.Contains(v, "-main.") { // only the newest build of main is kept
		b.Dir = mainDir
	}
	bin, err := u.Fetch(ctx, b)
	if err != nil {
		if b.Dir == mainDir {
			return fmt.Errorf("%w (only the newest build of main can be installed)", err)
		}
		return err
	}
	if err := u.swap(bin); err != nil {
		return err
	}
	if u.Restart != nil {
		if err := u.Restart(ctx); err != nil {
			return fmt.Errorf("installed %s, but restarting failed: %w; to roll back: sudo mv %s.prev %s && sudo systemctl restart zyphron-agent && sudo systemctl try-restart zyphron-server",
				v, err, u.Binary, u.Binary)
		}
	}
	return nil
}

// Fetch downloads b's binary for this machine and checks everything about it.
func (u *Upgrader) Fetch(ctx context.Context, b Build) ([]byte, error) {
	v := b.Version
	if v == "" || strings.ContainsAny(v+b.Dir, "/ ") {
		return nil, fmt.Errorf("version %q", v)
	}
	if !u.AllowDowngrade && Older(v, u.Current) {
		return nil, fmt.Errorf("v%s is older than the running %s: refusing to downgrade (--allow-downgrade to go back on purpose)", v, u.Current)
	}
	goos, arch := u.OS, u.Arch
	if goos == "" {
		goos = runtime.GOOS
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	base := strings.TrimSuffix(u.BaseURL, "/") + "/" + b.Dir + "/"
	sums, err := u.get(ctx, base+"checksums.txt", 1<<20)
	if err != nil {
		return nil, err
	}
	switch {
	case u.Verify != nil:
		bundle, err := u.get(ctx, base+"checksums.txt.sigstore.json", 1<<20)
		if err != nil {
			return nil, err
		}
		if err := u.Verify(ctx, b, sums, bundle); err != nil {
			return nil, fmt.Errorf("signature of checksums.txt: %w", err)
		}
	case u.RequireSignature:
		return nil, errors.New("this install requires signed releases, and cosign is not installed: install cosign, then upgrade again")
	}
	// The name holds the version, so a signed older build cannot pass for b.
	name := fmt.Sprintf("zyphron_%s_%s_%s.tar.gz", v, goos, arch)
	want, err := checksumOf(sums, name)
	if err != nil {
		return nil, err
	}
	arc, err := u.get(ctx, base+name, maxArchive)
	if err != nil {
		return nil, err
	}
	if got := sha256.Sum256(arc); hex.EncodeToString(got[:]) != want {
		return nil, fmt.Errorf("%s does not match its checksum in checksums.txt: refusing it", name)
	}
	bin, err := binaryIn(arc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return bin, nil
}

func (u *Upgrader) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	hc := u.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Minute}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", url, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("download %s: larger than %d bytes", url, limit)
	}
	return b, nil
}

func checksumOf(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[1] == name {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("checksums.txt has no checksum for %s: refusing to install it", name)
}

func binaryIn(arc []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(arc))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, errors.New("no zyphron binary in the archive")
		}
		if err != nil {
			return nil, err
		}
		if h.Name == "zyphron" && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, maxArchive))
		}
	}
}

// swap writes bin next to the installed binary, syncs it, keeps the old one as
// .prev and renames the new one into place (same directory: atomic).
func (u *Upgrader) swap(bin []byte) error {
	dir := filepath.Dir(u.Binary)
	old, err := os.ReadFile(u.Binary)
	if err == nil && bytes.Equal(old, bin) {
		return nil // the one before it stays what it was
	}
	tmp := filepath.Join(dir, ".zyphron.new")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // an executable
	if err != nil {
		return err
	}
	_, werr := f.Write(bin)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil { //nolint:gosec // an executable
		_ = os.Remove(tmp)
		return err
	}
	// At no time is there no binary: a power cut would leave the machine
	// without an agent.
	keep := filepath.Join(dir, ".zyphron.prev")
	_ = os.Remove(keep)
	err = os.Link(u.Binary, keep)
	if err == nil {
		err = os.Rename(keep, u.Binary+".prev")
	}
	if err == nil {
		err = os.Rename(tmp, u.Binary)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Older reports whether release v is older than current. An unknown current
// version ("", "dev", unparsable) is never newer.
func Older(v, current string) bool {
	a, aPre, ok1 := semver(v)
	b, bPre, ok2 := semver(current)
	if !ok1 || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	if aPre != bPre {
		return aPre // v0.2.0-rc.1 is older than v0.2.0
	}
	return aPre && preOlder(preOf(v), preOf(current))
}

func preOf(v string) string {
	v, _, _ = strings.Cut(v, "+")
	_, pre, _ := strings.Cut(v, "-")
	return pre
}

// preOlder compares pre-releases as semantic versioning says: part by part,
// numbers as numbers and before words, and the shorter first.
func preOlder(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(x), len(y)) {
		if x[i] == y[i] {
			continue
		}
		m, err1 := strconv.Atoi(x[i])
		n, err2 := strconv.Atoi(y[i])
		switch {
		case err1 == nil && err2 == nil:
			return m < n
		case err1 == nil || err2 == nil:
			return err1 == nil
		}
		return x[i] < y[i]
	}
	return len(x) < len(y)
}

func semver(s string) (n [3]int, pre, ok bool) {
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		pre = s[i] == '-'
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return n, false, false
	}
	for i, p := range parts {
		x, err := strconv.Atoi(p)
		if err != nil || x < 0 {
			return n, false, false
		}
		n[i] = x
	}
	return n, pre, true
}
