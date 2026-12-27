package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// KindCareCleaned: old images were removed to free disk space.
const KindCareCleaned = "care.cleaned"

// ImageRemover deletes a local image nothing uses and says how large it was
// (runtime.Docker satisfies it). It must refuse one a container uses.
type ImageRemover interface {
	RemoveImage(ctx context.Context, ref string) (size int64, err error)
}

// Cleaner removes images this agent pulled for releases that are long over.
// Only those: an image it did not pull (built by hand, an adopted container's)
// is never touched, and one that is needed again is pulled again.
type Cleaner struct {
	RT        runtime.Runtime
	StatePath string
	Keep      time.Duration // how long an image stays after it was last in the plan (default 7 days)
	KeepLow   time.Duration // the same while the disk is filling up (default 1 day)
	Every     time.Duration // default 1 h
	Now       func() time.Time
	Log       *slog.Logger

	mu     sync.Mutex
	loaded bool
	last   time.Time
	pulled map[string]time.Time // image -> when it was last needed
}

func (c *Cleaner) load() {
	if c.loaded {
		return
	}
	c.loaded = true
	c.pulled = map[string]time.Time{}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if err := loadJSON(c.StatePath, &c.pulled); err != nil {
		c.Log.Error("list of pulled images unreadable; starting afresh", "err", err)
		c.pulled = map[string]time.Time{}
	}
}

// Pulled records that the agent fetched image.
func (c *Cleaner) Pulled(image string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	c.pulled[image] = c.Now()
	if err := saveJSON(c.StatePath, c.pulled); err != nil {
		c.Log.Error("save the list of pulled images", "err", err)
	}
}

// Tick removes what is due, at most once per Every.
func (c *Cleaner) Tick(ctx context.Context, p plan.Plan, system []plan.Container, diskLow bool) []release.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	now := c.Now()
	every, keep := c.Every, c.Keep
	if every == 0 {
		every = time.Hour
	}
	if keep == 0 {
		keep = 7 * 24 * time.Hour
	}
	if diskLow {
		if keep = c.KeepLow; keep == 0 {
			keep = 24 * time.Hour
		}
	}
	if now.Sub(c.last) < every {
		return nil
	}
	c.last = now
	rm, ok := c.RT.(ImageRemover)
	if !ok {
		return nil
	}
	obs, err := c.RT.List(ctx)
	if err != nil {
		return nil // Docker is away: nothing is known to be unused
	}
	var needed []string
	for _, o := range obs {
		needed = append(needed, o.Image)
	}
	for _, list := range [][]plan.Container{p.Containers, system} {
		for _, x := range list {
			needed = append(needed, x.Image)
		}
	}
	for _, s := range p.Services {
		for _, v := range []*plan.Version{s.Stable, s.Candidate} {
			if v != nil {
				needed = append(needed, v.Container.Image)
			}
		}
	}
	var gone []string
	var freed int64
	for image, at := range c.pulled {
		if slices.Contains(needed, image) {
			c.pulled[image] = now
			continue
		}
		if now.Sub(at) < keep {
			continue
		}
		size, err := rm.RemoveImage(ctx, image)
		if err != nil {
			c.Log.Warn("old image not removed", "image", image, "err", err)
			continue
		}
		delete(c.pulled, image)
		gone, freed = append(gone, image), freed+size
	}
	if err := saveJSON(c.StatePath, c.pulled); err != nil {
		c.Log.Error("save the list of pulled images", "err", err)
	}
	if len(gone) == 0 {
		return nil
	}
	slices.Sort(gone)
	return []release.Event{{ID: fmt.Sprintf("clean-%d", now.UnixNano()), Service: "host", Kind: KindCareCleaned, At: now.UTC(),
		Message: fmt.Sprintf("removed %d old images nothing uses, up to %.1f GB: %s", len(gone), float64(freed)/float64(1<<30), strings.Join(gone[:min(len(gone), 5)], ", ")),
		Numbers: map[string]float64{"images": float64(len(gone)), "bytes": float64(freed)}}}
}
