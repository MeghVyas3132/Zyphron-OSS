package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

type runStore struct {
	pipeline.Store
	active []string
}

func (s *runStore) CreateRun(context.Context, pipeline.Run) (string, error) {
	s.active = append(s.active, "new")
	return "new", nil
}

func (s *runStore) InterruptRuns(_ context.Context, keep []string) ([]string, error) {
	return slices.DeleteFunc(slices.Clone(s.active), func(id string) bool { return slices.Contains(keep, id) }), nil
}

// A server that takes over ends the previous one's runs, never its own.
func TestCutOffKeepsOwnRuns(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"old", "new"} {
		if err := os.Mkdir(filepath.Join(dir, id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st := &runStore{active: []string{"old"}}
	own := &ownRuns{Store: st, db: st, sources: dir}
	if _, err := own.CreateRun(t.Context(), pipeline.Run{}); err != nil {
		t.Fatal(err)
	}
	if ids, err := own.cutOff(t.Context()); err != nil || !slices.Equal(ids, []string{"old"}) {
		t.Fatalf("cut off %v, %v", ids, err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != "new" {
		t.Fatalf("checkouts left: %v", left)
	}
}

type selfStatus func() string

func (f selfStatus) ReleaseStatus(context.Context, string) (string, error) { return f(), nil }

// During a self-deploy the previous server is still at work: it is only over
// for its runs once the release has held.
func TestPreviousServerStopped(t *testing.T) {
	for name, c := range map[string]struct {
		promoted, atLeast time.Duration
		end               string
		want              bool
	}{
		"held":                  {15 * time.Minute, 15 * time.Minute, db.StatusPromoted, true},
		"promoted by hand":      {time.Minute, 15 * time.Minute, db.StatusPromoted, true}, // the old one stays warm
		"switched back":         {time.Minute, time.Minute, "rolled_back", false},
		"a newer one took over": {time.Minute, time.Minute, "superseded", false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				got := previousStopped(t.Context(), selfStatus(func() string {
					if time.Since(start) < c.promoted {
						return db.StatusReleasing
					}
					return c.end
				}), "r1")
				if took := time.Since(start); got != c.want || took < c.atLeast || took > 20*time.Minute {
					t.Fatalf("%v after %s", got, took)
				}
			})
		})
	}
}
