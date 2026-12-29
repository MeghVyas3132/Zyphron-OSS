package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// ownRuns is the pipeline's store. It remembers the runs this server process
// started: every other unfinished one is a previous server's.
type ownRuns struct {
	pipeline.Store
	db interface {
		InterruptRuns(ctx context.Context, keep []string) ([]string, error)
	}
	sources string // the checkouts, one directory per run

	mu  sync.Mutex
	ids []string
}

// CreateRun implements pipeline.Store.
func (o *ownRuns) CreateRun(ctx context.Context, r pipeline.Run) (string, error) {
	o.mu.Lock() // cutOff must know every run it can see
	defer o.mu.Unlock()
	id, err := o.Store.CreateRun(ctx, r)
	if err == nil {
		o.ids = append(o.ids, id)
	}
	return id, err
}

// cutOff marks the runs a previous server left unfinished as interrupted and
// removes their checkouts. That server must have stopped: it works on them.
func (o *ownRuns) cutOff(ctx context.Context) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ids, err := o.db.InterruptRuns(ctx, o.ids)
	if err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(o.sources); err == nil {
		for _, e := range entries {
			if !slices.Contains(o.ids, e.Name()) {
				_ = os.RemoveAll(filepath.Join(o.sources, e.Name()))
			}
		}
	}
	return ids, nil
}

// How often a self-deployed server asks whether its release has ended, and how
// long the previous server may take to stop.
const (
	selfReleasePoll = 10 * time.Second
	selfReleaseStop = time.Minute
)

// previousStopped returns once the server that release id of Zyphron itself
// replaced has stopped: it stays warm, builds included, until the release has
// held, and for the whole hold when the owner promoted it earlier. It is false
// when this release did not last: the previous server goes on, with its runs.
func previousStopped(ctx context.Context, d interface {
	ReleaseStatus(ctx context.Context, id string) (string, error)
}, id string) bool {
	hold := time.Now().Add(plan.DefaultReleasePolicy().BlueGreenHold.D())
	for {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(selfReleasePoll):
		}
		switch st, err := d.ReleaseStatus(ctx, id); {
		case err != nil || st == db.StatusReleasing:
			continue
		case st != db.StatusPromoted:
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(max(time.Until(hold), 0) + selfReleaseStop):
			return true
		}
	}
}
