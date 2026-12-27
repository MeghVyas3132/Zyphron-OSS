package runtime

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

// OOMKill is a container of a Zyphron service killed for running out of memory.
type OOMKill struct {
	Service string // the art.zyphron.service label
	At      time.Time
}

// OOMKills streams OOM kills of Zyphron-managed containers until ctx ends,
// reconnecting to Docker after an error (see oomDetector).
func (d *Docker) OOMKills(ctx context.Context) <-chan OOMKill {
	out := make(chan OOMKill, 16)
	go func() {
		defer close(out)
		backoff := time.Second
		for ctx.Err() == nil {
			res := d.cli.Events(ctx, client.EventsListOptions{Filters: make(client.Filters).
				Add("type", string(events.ContainerEventType)).Add("event", "oom").Add("event", "die").Add("event", "kill").
				Add("label", LabelManaged+"=true")})
			err := d.forward(ctx, res, out)
			if ctx.Err() != nil {
				return
			}
			if err == nil || errors.Is(err, io.EOF) {
				backoff = time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, time.Minute)
		}
	}()
	return out
}

func (d *Docker) forward(ctx context.Context, res client.EventsResult, out chan<- OOMKill) error {
	det := &oomDetector{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-res.Err:
			return err
		case m := <-res.Messages:
			svc := m.Actor.Attributes[LabelService]
			if svc == "" {
				continue
			}
			at := time.Unix(0, m.TimeNano)
			if m.TimeNano == 0 {
				at = time.Unix(m.Time, 0)
			}
			k, ok := det.event(m.Actor.ID, string(m.Action), m.Actor.Attributes["exitCode"], svc, at)
			if !ok {
				continue
			}
			select {
			case out <- k:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// oomDetector turns container events into OOM kills. Docker's oom event is
// one; on cgroup v2 Docker sometimes sends none, and the kill shows only as a
// die with exit code 137. A SIGKILL from Docker itself (stop, kill, rm -f)
// is announced by a kill event; the kernel's OOM kill is not. So a die with
// 137 and no recent kill or oom event for that container is an OOM kill.
// The two can come in either order, so what follows within oomSame is the same
// kill.
type oomDetector struct {
	killed map[string]time.Time // Docker sent the container a signal
	oomed  map[string]time.Time // Docker reported an OOM kill
	last   map[string]time.Time // the last kill counted
}

const oomSame = time.Second

const oomExplains = 2 * time.Minute // how long a kill or oom event explains a death

func (d *oomDetector) event(id, action, exitCode, service string, at time.Time) (OOMKill, bool) {
	_, announced := d.oomed[id]
	if !d.isKill(id, action, exitCode, at) {
		return OOMKill{}, false
	}
	if last, ok := d.last[id]; ok && at.Sub(last).Abs() < oomSame {
		if action == "oom" && !announced {
			delete(d.oomed, id) // the death came first: this explains no later one
		}
		return OOMKill{}, false
	}
	d.last[id] = at
	return OOMKill{Service: service, At: at}, true
}

func (d *oomDetector) isKill(id, action, exitCode string, at time.Time) bool {
	if d.killed == nil {
		d.killed, d.oomed, d.last = map[string]time.Time{}, map[string]time.Time{}, map[string]time.Time{}
	}
	for _, m := range []map[string]time.Time{d.killed, d.oomed, d.last} {
		for k, t := range m {
			if at.Sub(t) > oomExplains {
				delete(m, k)
			}
		}
	}
	switch action {
	case "kill":
		d.killed[id] = at
	case "oom":
		d.oomed[id] = at
		return true
	case "die":
		_, killed := d.killed[id]
		_, oomed := d.oomed[id]
		delete(d.killed, id)
		delete(d.oomed, id)
		return exitCode == "137" && !killed && !oomed
	}
	return false
}
