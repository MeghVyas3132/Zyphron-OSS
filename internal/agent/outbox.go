package agent

import (
	"log/slog"
	"sync"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// outbox passes events on to the queue. One that cannot be stored (the disk is
// full, say, and that is what it reports) waits here and goes with the next:
// whoever raised it says it once.
type outbox struct {
	queue func([]release.Event) error
	log   *slog.Logger

	mu      sync.Mutex
	waiting []release.Event
}

// maxOutbox bounds what waits; the oldest matter most, they began it.
const maxOutbox = 1000

// put never fails; it returns an error only to be of the type of a queue's.
func (o *outbox) put(evs []release.Event) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.waiting = append(o.waiting, evs...)
	if len(o.waiting) == 0 {
		return nil
	}
	if err := o.queue(o.waiting); err != nil {
		o.log.Error("queue events; they are tried again", "waiting", len(o.waiting), "err", err)
		o.waiting = o.waiting[:min(len(o.waiting), maxOutbox)]
		return nil
	}
	o.waiting = nil
	return nil
}
