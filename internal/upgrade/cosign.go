package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// The cosign that checks signatures where none is installed. Its checksum is
// part of this binary, so whoever can change a release cannot also replace the
// program that would notice.
const cosignVersion = "v3.1.7"

var cosignSums = map[string]string{
	"amd64": "51c91de4d1a42872db0067b48518175e8cb08f6c1d53c21bdc8cb1c552f53afe",
	"arm64": "c84ae4e7cf6e53144927a255cc74f160d737d916332d2e78eec681ec33b90977",
}

// Cosign is the installed one, or a pinned one downloaded into dir. The caller
// removes it with done.
func Cosign(ctx context.Context, dir string) (path string, done func(), err error) {
	if p, err := exec.LookPath("cosign"); err == nil {
		return p, func() {}, nil
	}
	want, ok := cosignSums[runtime.GOARCH]
	if !ok || runtime.GOOS != "linux" {
		return "", nil, fmt.Errorf("no cosign for %s/%s: install it", runtime.GOOS, runtime.GOARCH)
	}
	url := "https://github.com/sigstore/cosign/releases/download/" + cosignVersion + "/cosign-linux-" + runtime.GOARCH
	return fetchCosign(ctx, url, want, dir)
}

func fetchCosign(ctx context.Context, url, want, dir string) (string, func(), error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("download cosign: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("download cosign: %s", resp.Status)
	}
	path := filepath.Join(dir, "cosign")
	done := func() { _ = os.Remove(path) }
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700) //nolint:gosec // an executable, in the updater's directory
	if err != nil {
		return "", nil, err
	}
	h := sha256.New()
	_, werr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 400<<20))
	if err := errors.Join(werr, f.Close()); err != nil {
		done()
		return "", nil, fmt.Errorf("download cosign: %w", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		done()
		return "", nil, errors.New("the downloaded cosign is not the expected one: refusing it")
	}
	return path, done, nil
}

// repoOf is the GitHub repository releases at base come from, or "".
func repoOf(base string) string {
	repo, ok := strings.CutPrefix(strings.TrimSuffix(base, "/"), "https://github.com/")
	repo, ok2 := strings.CutSuffix(repo, "/releases/download")
	if !ok || !ok2 {
		return ""
	}
	return repo
}

// signer is who may sign b: the release workflow run for a v* tag, or the one
// that builds main, run on main. A mirror serves what the default repository signed.
func signer(base string, b Build) string {
	repo := repoOf(base)
	if repo == "" {
		repo = repoOf(DefaultBaseURL)
	}
	by := `release\.yml@refs/tags/v`
	if b.Dir == mainDir {
		by = `main\.yml@refs/heads/main$`
	}
	return `^https://github\.com/` + regexp.QuoteMeta(repo) + `/\.github/workflows/` + by
}

// VerifyWith checks the keyless signature GitHub Actions made on checksums.txt.
func VerifyWith(cosign, base string) func(ctx context.Context, b Build, sums, bundle []byte) error {
	return func(ctx context.Context, b Build, sums, bundle []byte) error {
		dir, err := os.MkdirTemp("", "zyphron-verify-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		s, sig := filepath.Join(dir, "checksums.txt"), filepath.Join(dir, "checksums.txt.sigstore.json")
		if err := errors.Join(os.WriteFile(s, sums, 0o600), os.WriteFile(sig, bundle, 0o600)); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, cosign, "verify-blob", "--bundle", sig, s, //nolint:gosec // cosign from PATH or pinned, fixed arguments
			"--certificate-identity-regexp", signer(base, b),
			"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com")
		cmd.Env = append(os.Environ(), "HOME="+dir) // it caches there, and a service has no home
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("cosign: %w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}
