// Package source turns a commit into a directory to build from: it unpacks a
// tarball (GitHub's tarball endpoint, or git archive) without letting it write
// outside that directory or grow past limits.
package source

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"strings"
)

// Limits caps what one checkout may unpack.
type Limits struct {
	MaxBytes int64 // file contents in all
	MaxFiles int   // entries of any kind
}

// DefaultLimits are 2 GiB and 200,000 entries.
var DefaultLimits = Limits{MaxBytes: 2 << 30, MaxFiles: 200_000}

// Fetch unpacks the gzip tarball r into dir, dropping its single top-level
// directory. It refuses entries that would land outside dir (absolute paths,
// "..", symlinks resolving outside), hard links, devices and FIFOs.
func Fetch(ctx context.Context, r io.Reader, dir string, lim Limits) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("source: not a gzip tarball: %w", err)
	}
	defer func() { _ = gz.Close() }()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	tr := tar.NewReader(gz)
	var size int64
	var files int
	var links []string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("source: read tarball: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		rel, err := strip(h.Name)
		if err != nil {
			return err
		}
		if rel == "" {
			continue // the top-level directory itself
		}
		if files++; files > lim.MaxFiles {
			return fmt.Errorf("source: more than %d files", lim.MaxFiles)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o755); err != nil {
				return fmt.Errorf("source: %s: %w", rel, err)
			}
		case tar.TypeReg:
			n, err := writeFile(root, rel, h.Mode, tr, lim.MaxBytes-size)
			size += n
			if errors.Is(err, errTooBig) {
				return fmt.Errorf("source: the checkout is larger than the %d-byte limit", lim.MaxBytes)
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			if path.IsAbs(h.Linkname) || escapes(path.Join(path.Dir(rel), h.Linkname)) { //nolint:gosec // this is the traversal check
				return fmt.Errorf("source: link %s points outside the checkout (%s)", rel, h.Linkname)
			}
			if err := root.MkdirAll(path.Dir(rel), 0o755); err != nil {
				return fmt.Errorf("source: %s: %w", rel, err)
			}
			if err := root.Symlink(h.Linkname, rel); err != nil {
				return fmt.Errorf("source: %s: %w", rel, err)
			}
			links = append(links, rel)
		case tar.TypeLink:
			return fmt.Errorf("source: %s: hard links are not allowed", rel)
		default:
			return fmt.Errorf("source: %s is not a file, directory or symlink", rel)
		}
	}
	// A link may still leave the checkout through another link; resolve each
	// one inside the root (a link to something missing is fine).
	for _, l := range links {
		if _, err := root.Stat(l); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("source: link %s points outside the checkout: %w", l, err)
		}
	}
	return nil
}

// strip validates an entry name and drops its first component.
func strip(name string) (string, error) {
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("source: %s is outside the checkout", name)
	}
	parts := strings.Split(strings.TrimSuffix(name, "/"), "/")
	for _, p := range parts {
		if p == ".." {
			return "", fmt.Errorf("source: %s is outside the checkout", name)
		}
	}
	rel := path.Clean(strings.Join(parts[1:], "/"))
	if rel == "." {
		return "", nil
	}
	return rel, nil
}

var errTooBig = errors.New("too big")

func escapes(p string) bool { return p == ".." || strings.HasPrefix(p, "../") }

func writeFile(root *os.Root, rel string, mode int64, r io.Reader, budget int64) (int64, error) {
	if err := root.MkdirAll(path.Dir(rel), 0o755); err != nil {
		return 0, fmt.Errorf("source: %s: %w", rel, err)
	}
	perm := fs.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	f, err := root.OpenFile(rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return 0, fmt.Errorf("source: %s: %w", rel, err)
	}
	n, err := io.Copy(f, io.LimitReader(r, max(budget, 0)+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, fmt.Errorf("source: %s: %w", rel, err)
	}
	if n > budget {
		return n, errTooBig
	}
	return n, nil
}

// LocalGit checks out ref of the git repository at repoPath into dir (for
// tests and self-hosted repositories without GitHub), through git archive.
func LocalGit(ctx context.Context, repoPath, ref, dir string, lim Limits) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "archive", "--format=tar.gz", "--prefix=src/", "--", ref)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("git archive: %w", err)
	}
	ferr := Fetch(ctx, out, dir, lim)
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git archive %s: %w: %s", ref, err, strings.TrimSpace(stderr.String()))
	}
	return ferr
}
