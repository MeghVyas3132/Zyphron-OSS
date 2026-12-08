package compose

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// composeFile reports whether name is a file docker compose reads.
func composeFile(name string) bool {
	for _, base := range []string{"compose", "docker-compose"} {
		if strings.HasPrefix(name, base+".") && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			return true
		}
	}
	return false
}

// Archive moves a Compose project's directory aside once Zyphron runs it, so
// `docker compose up` (or `down`, which would remove adopted containers that
// still carry the project's labels) cannot run in either place: the
// directory becomes <dir>.migrated-<date> with its compose files renamed
// *.migrated, and a README takes its place. It returns the new path.
func Archive(dir, project string, now time.Time) (string, error) {
	dir = filepath.Clean(dir)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("compose directory %s: not a directory (%v)", dir, err)
	}
	if !filepath.IsAbs(dir) || dir == "/" || filepath.Dir(dir) == "/" {
		return "", fmt.Errorf("%s is too near the root to move: give the project's own directory (--dir)", dir)
	}
	if home, err := os.UserHomeDir(); err == nil && filepath.Clean(home) == dir {
		return "", fmt.Errorf("%s is a home directory: move the project into its own directory first", dir)
	}
	found := false
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		found = found || (!e.IsDir() && composeFile(e.Name()))
	}
	if !found {
		return "", fmt.Errorf("%s has no compose file: not a Compose project's directory", dir)
	}
	moved := dir + ".migrated-" + now.UTC().Format("20060102")
	if _, err := os.Lstat(moved); !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%s exists already: move it away first", moved)
	}
	if err := os.Rename(dir, moved); err != nil {
		return "", err
	}
	entries, err = os.ReadDir(moved)
	if err != nil {
		return moved, err
	}
	for _, e := range entries {
		if !e.IsDir() && composeFile(e.Name()) {
			if err := os.Rename(filepath.Join(moved, e.Name()), filepath.Join(moved, e.Name()+".migrated")); err != nil {
				return moved, err
			}
		}
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		return moved, err
	}
	readme := fmt.Sprintf(`The Compose project %q is run by Zyphron since %s.

Its files are in %s (the compose files renamed *.migrated).
Do not run docker compose for it: its databases are adopted by Zyphron
and still carry the project's labels, so "docker compose down" would
remove them. Manage it with zyphron instead (zyphron adopted list, ...).
`, project, now.UTC().Format("2006-01-02"), moved)
	return moved, os.WriteFile(filepath.Join(dir, "README"), []byte(readme), 0o644) //nolint:gosec // a README for people
}
