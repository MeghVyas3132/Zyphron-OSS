package agent

import (
	"context"
	"errors"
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

	cleaning bool            // the owner asked for it, and it goes on
	said     []release.Event // for the next Tick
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

// Used records that something runs image for a moment, a backup or a test, which
// no look at the containers would see.
func (c *Cleaner) Used(image string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	if at, ok := c.pulled[image]; !ok || c.Now().Sub(at) < time.Hour {
		return
	}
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
	if said := c.said; len(said) > 0 {
		c.said = nil
		return said
	}
	if now.Sub(c.last) < every || c.cleaning {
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

// imageLister knows the machine's images (runtime.Docker).
type imageLister interface {
	ImageRemover
	Images(ctx context.Context) ([]runtime.LocalImage, error)
}

// freshImage is how long a new image is left alone: a release may be about to
// use it.
const freshImage = time.Hour

// Disk tells what the images take, and removes unused ones when asked to. An
// image a container uses or q.Keep names always stays. Removing goes on when it
// takes longer than wait; Cleaning says so, and Tick reports the end.
func (c *Cleaner) Disk(ctx context.Context, q plan.DiskAsk, wait time.Duration) (plan.DiskStatus, error) {
	d, ok := c.RT.(imageLister)
	if !ok {
		return plan.DiskStatus{}, errors.New("this agent cannot list images")
	}
	list, err := d.Images(ctx)
	if err != nil {
		return plan.DiskStatus{}, err
	}
	var out plan.DiskStatus
	var due []runtime.LocalImage
	c.mu.Lock()
	c.load()
	out.Cleaning = c.cleaning
	for _, i := range list {
		out.Images++
		out.Bytes += i.Size
		unused, mine := c.unused(i, q.Keep)
		switch {
		case !unused:
			continue
		case mine:
			out.Unused, out.UnusedBytes = out.Unused+1, out.UnusedBytes+i.Size
		default:
			out.Others, out.OthersBytes = out.Others+1, out.OthersBytes+i.Size
		}
		if mine || q.All {
			due = append(due, i)
		}
	}
	if !q.Clean || out.Cleaning || len(due) == 0 {
		c.mu.Unlock()
		return out, nil
	}
	c.cleaning = true
	c.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.remove(context.WithoutCancel(ctx), d, due, q.Keep)
	}()
	select {
	case <-done:
		return c.Disk(ctx, plan.DiskAsk{Keep: q.Keep}, 0)
	case <-time.After(wait):
		out.Cleaning = true
		return out, nil
	}
}

// unused says nothing needs i, and whether it can go without asking: the agent
// pulled it. One without a name may be the owner's only copy. Needs c.mu.
func (c *Cleaner) unused(i runtime.LocalImage, keep []string) (unused, mine bool) {
	names := append([]string{i.ID}, i.Names...)
	needed := func(n string) bool { return slices.Contains(keep, n) }
	if i.Used || c.Now().Sub(i.Created) < freshImage || slices.ContainsFunc(names, needed) {
		return false, false
	}
	for _, n := range names {
		if at, ok := c.pulled[n]; ok {
			if c.Now().Sub(at) < freshImage {
				return false, false
			}
			mine = true
		}
	}
	return true, mine
}

func (c *Cleaner) remove(ctx context.Context, d ImageRemover, due []runtime.LocalImage, keep []string) {
	removed, freed := 0, int64(0)
	for _, i := range due {
		c.mu.Lock()
		unused, _ := c.unused(i, keep) // it may have been pulled again meanwhile
		c.mu.Unlock()
		if !unused {
			continue
		}
		refs := i.Names
		if len(refs) == 0 {
			refs = []string{i.ID}
		}
		gone := true
		for _, ref := range refs { // the last one takes the image along
			if _, err := d.RemoveImage(ctx, ref); err != nil {
				c.Log.Warn("unused image not removed", "image", ref, "err", err)
				gone = false
			}
		}
		if gone {
			removed, freed = removed+1, freed+i.Size
			c.mu.Lock()
			for _, ref := range append([]string{i.ID}, i.Names...) {
				delete(c.pulled, ref)
			}
			c.mu.Unlock()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleaning = false
	if err := saveJSON(c.StatePath, c.pulled); err != nil {
		c.Log.Error("save the list of pulled images", "err", err)
	}
	now := c.Now()
	c.said = append(c.said, release.Event{ID: fmt.Sprintf("clean-%d", now.UnixNano()), Service: "host", Kind: KindCareCleaned, At: now.UTC(),
		Message: fmt.Sprintf("you had %d of %d unused images removed, up to %.1f GB", removed, len(due), float64(freed)/float64(1<<30)),
		Numbers: map[string]float64{"images": float64(removed), "bytes": float64(freed)}})
}
