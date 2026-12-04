package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/moby/buildkit/client"
	"github.com/tonistiigi/fsutil"
	"golang.org/x/sync/errgroup"
)

// Builder builds images with a BuildKit daemon and pushes them to a registry.
type Builder struct {
	// Addr is buildkitd's address: unix:///run/zyphron/buildkit/buildkitd.sock
	// or tcp://host:port.
	Addr    string
	Arch    string        // target architecture; default: this host's
	Timeout time.Duration // per build; default 30 minutes
	HTTP    *http.Client  // registry client for CheckArch
}

// Build builds spec from the checkout in srcDir and pushes it as image (a name
// the BuildKit daemon can push to; plain HTTP registries are allowed). Build
// steps stream to logs as lines. It returns the pushed manifest's digest.
func (b Builder) Build(ctx context.Context, spec Spec, srcDir, image string, logs io.Writer) (string, error) {
	if spec.Kind == KindRailpack {
		return "", errors.New("this repository has no Dockerfile and no framework Zyphron knows; add a Dockerfile or a build section in zyphron.yaml")
	}
	if len(spec.Dockerfile) == 0 {
		return "", errors.New("build: no Dockerfile")
	}
	ctxDir, err := within(srcDir, spec.Context)
	if err != nil {
		return "", err
	}
	timeout := b.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dfDir, err := os.MkdirTemp("", "zyphron-dockerfile-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dfDir) }()
	if err := os.WriteFile(filepath.Join(dfDir, "Dockerfile"), spec.Dockerfile, 0o600); err != nil {
		return "", err
	}
	contextFS, err := fsutil.NewFS(ctxDir)
	if err != nil {
		return "", err
	}
	dockerfileFS, err := fsutil.NewFS(dfDir)
	if err != nil {
		return "", err
	}
	c, err := client.New(ctx, b.Addr)
	if err != nil {
		return "", fmt.Errorf("buildkit %s: %w", b.Addr, err)
	}
	defer func() { _ = c.Close() }()

	if logs == nil {
		logs = io.Discard
	}
	status := make(chan *client.SolveStatus)
	var resp *client.SolveResponse
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		var err error
		resp, err = c.Solve(gctx, nil, client.SolveOpt{
			Frontend:      "dockerfile.v0",
			FrontendAttrs: map[string]string{"filename": "Dockerfile", "platform": "linux/" + b.arch()},
			LocalMounts:   map[string]fsutil.FS{"context": contextFS, "dockerfile": dockerfileFS},
			Exports: []client.ExportEntry{{Type: client.ExporterImage, Attrs: map[string]string{
				"name": image, "push": "true", "registry.insecure": "true",
			}}},
		}, status)
		return err
	})
	g.Go(func() error {
		writeProgress(status, logs)
		return nil
	})
	if err := g.Wait(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("build stopped: %w", context.Cause(ctx))
		}
		return "", fmt.Errorf("build: %w", err)
	}
	digest := resp.ExporterResponse["containerimage.digest"]
	if digest == "" {
		return "", errors.New("build: BuildKit returned no image digest")
	}
	return digest, nil
}

// within resolves rel under dir and refuses a path that leaves it.
func within(dir, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if rel == "" {
		clean = "."
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("build context %q is outside the repository", rel)
	}
	// BuildKit reads the context directory following symlinks: resolve them and
	// check again.
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(filepath.Join(dir, clean))
	if err != nil {
		return "", fmt.Errorf("build context %q: %w", rel, err)
	}
	if r, err := filepath.Rel(root, real); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("build context %q is outside the repository", rel)
	}
	return real, nil
}

// writeProgress prints each step once when it starts, its output, and errors.
func writeProgress(ch chan *client.SolveStatus, w io.Writer) {
	started := map[string]bool{}
	names := map[string]string{}
	for st := range ch {
		for _, v := range st.Vertexes {
			id := v.Digest.String()
			names[id] = v.Name
			if v.Started != nil && !started[id] {
				started[id] = true
				_, _ = fmt.Fprintf(w, "=> %s\n", v.Name)
			}
			if v.Error != "" && !strings.Contains(v.Error, "context canceled") {
				_, _ = fmt.Fprintf(w, "ERROR %s: %s\n", v.Name, v.Error)
			}
		}
		for _, l := range st.Logs {
			for _, line := range strings.Split(strings.TrimRight(string(l.Data), "\n"), "\n") {
				_, _ = fmt.Fprintf(w, "   %s\n", line)
			}
		}
	}
}
