package runtime

import (
	"context"
	"fmt"
	"regexp"
)

// startTries is how often a container's start fails in a row before it is made anew.
const startTries = 3

// StartFailures starts containers Zyphron made, and removes one whose start
// keeps failing, for the caller to make it anew. A start that
// failed half-way (a full disk) leaves a container without its files, which
// Docker never starts again. The zero value is ready; not for concurrent use.
type StartFailures struct{ n map[string]int }

// Start starts o, or says why not and whether o was removed.
func (s *StartFailures) Start(ctx context.Context, rt Runtime, o Observed) (removed bool, err error) {
	err = rt.Start(ctx, o.ID)
	if err == nil {
		delete(s.n, o.ID)
		return false, nil
	}
	if s.n == nil {
		s.n = map[string]int{}
	}
	if s.n[o.ID]++; s.n[o.ID] < startTries || o.State == "paused" {
		return false, err
	}
	if have, ierr := rt.HasImage(ctx, o.Image); ierr != nil || !have {
		return false, err // it could not be made again
	}
	if keepsData(ctx, rt, o.ID) {
		return false, err
	}
	if rerr := rt.Remove(ctx, o.ID); rerr != nil {
		return false, fmt.Errorf("%w; and it cannot be removed: %w", err, rerr)
	}
	delete(s.n, o.ID)
	return true, fmt.Errorf("%w; it is made anew", err)
}

// anonymousVolume is the name Docker gives a volume nobody named.
var anonymousVolume = regexp.MustCompile(`^[0-9a-f]{64}:`)

// keepsData reports whether removing container id would delete data: that in a
// volume without a name goes with its container. Not knowing counts as yes.
func keepsData(ctx context.Context, rt Runtime, id string) bool {
	r, ok := rt.(interface {
		Inspect(ctx context.Context, ref string) (Inspected, error)
	})
	if !ok {
		return true
	}
	in, err := r.Inspect(ctx, id)
	if err != nil {
		return true
	}
	for _, m := range in.Mounts {
		if anonymousVolume.MatchString(m) {
			return true
		}
	}
	return false
}
