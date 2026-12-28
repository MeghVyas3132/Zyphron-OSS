package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/source"
)

// LocalSource checks out git repositories on the server's disk, for manual
// runs. Only repositories under Root are allowed; an empty Root allows none.
type LocalSource struct {
	Root   string
	Limits source.Limits // zero: source.DefaultLimits
}

// Fetch implements Source: it resolves req.Ref to a commit and extracts it into dir.
func (l LocalSource) Fetch(ctx context.Context, req Request, dir string) (string, error) {
	if l.Root == "" {
		return "", errors.New("runs from a local repository are not allowed on this server (see --local-repos)")
	}
	if req.Repo == "" {
		return "", errors.New("no repository given")
	}
	if strings.HasPrefix(req.Ref, "-") || req.Ref == "" {
		return "", fmt.Errorf("ref %q is not valid", req.Ref)
	}
	root, err := filepath.EvalSymlinks(l.Root)
	if err != nil {
		return "", err
	}
	repo, err := filepath.EvalSymlinks(req.Repo)
	if err != nil {
		return "", fmt.Errorf("repository: %w", err)
	}
	if rel, err := filepath.Rel(root, repo); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("repository %s is outside %s", req.Repo, l.Root)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", repo, "rev-parse", "--verify", "--quiet", "--end-of-options",
		req.Ref+"^{commit}").Output()
	if err != nil {
		return "", fmt.Errorf("ref %q not found in %s", req.Ref, req.Repo)
	}
	sha := strings.TrimSpace(string(out))
	lim := l.Limits
	if lim == (source.Limits{}) {
		lim = source.DefaultLimits
	}
	if err := source.LocalGit(ctx, repo, sha, dir, lim); err != nil {
		return "", err
	}
	return sha, nil
}

// Sources picks a run's source from its repository: an absolute path is a
// git repository on the server, anything else a GitHub owner/name.
type Sources struct {
	Local  Source
	GitHub Source // nil: GitHub is not set up
}

// Fetch checks out req from the matching source.
func (s Sources) Fetch(ctx context.Context, req Request, dir string) (string, error) {
	switch {
	case req.Repo == "":
		return "", errors.New("no repository: link the service (zyphron services link) or give --repo")
	case filepath.IsAbs(req.Repo):
		return s.Local.Fetch(ctx, req, dir)
	case s.GitHub == nil:
		return "", errors.New("GitHub is not set up on this server (it needs a public dashboard address or ZYPHRON_PUBLIC_URL, and zyphron github setup)")
	default:
		return s.GitHub.Fetch(ctx, req, dir)
	}
}
