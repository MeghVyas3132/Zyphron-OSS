// Package agent is the node agent: it persists the last plan and reconciles the
// host to it.
package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Store keeps the last applied plan on disk so the agent survives restarts and
// server outages.
type Store struct {
	Path string
}

// Load returns the stored plan. ok is false when no plan has been stored. A
// corrupt or invalid file is an error, never a partially loaded plan.
func (s Store) Load() (p plan.Plan, ok bool, err error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return plan.Plan{}, false, nil
	}
	if err != nil {
		return plan.Plan{}, false, fmt.Errorf("read plan: %w", err)
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return plan.Plan{}, false, fmt.Errorf("decode plan %s: %w", s.Path, err)
	}
	if err := p.Validate(); err != nil {
		return plan.Plan{}, false, fmt.Errorf("stored plan %s is invalid: %w", s.Path, err)
	}
	return p, true, nil
}

// Save validates p and writes it atomically: temp file, fsync, rename, fsync dir.
// It refuses a revision lower than the stored one.
func (s Store) Save(p plan.Plan) error {
	if err := p.Validate(); err != nil {
		return fmt.Errorf("refusing to store invalid plan: %w", err)
	}
	if cur, ok, err := s.Load(); err == nil && ok && p.Revision < cur.Revision {
		return fmt.Errorf("refusing to store revision %d over %d", p.Revision, cur.Revision)
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("encode plan: %w", err)
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".plan-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // no-op after a successful rename
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write plan: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync plan: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close plan: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.Path); err != nil {
		return fmt.Errorf("replace plan: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
