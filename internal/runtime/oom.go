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
	ID      string // of the container
	Service string // the zyphron.service label
	At      time.Time
}

// OOMKills streams OOM kills of Zyphron-managed containers until ctx ends (see
// oomDetector).
func (d *Docker) OOMKills(ctx context.Context) <-chan OOMKill {
	det := &oomDetector{}
	return follow(ctx, d, make(client.Filters).Add("event", "oom").Add("event", "die").Add("event", "kill").
		Add("label", LabelManaged+"=true"), func(m events.Message) (OOMKill, bool) { return d.oomKill(det, m) })
}

func (d *Docker) oomKill(det *oomDetector, m events.Message) (OOMKill, bool) {
	svc := m.Actor.Attributes[LabelService]
	if svc == "" {
		return OOMKill{}, false
	}
	at := time.Unix(0, m.TimeNano)
	if m.TimeNano == 0 {
		at = time.Unix(m.Time, 0)
	}
	if m.Action == events.ActionDie {
		// Signal's own kill, which Docker did not see and has no event for.
		if sent, ok := d.ended.LoadAndDelete(m.Actor.ID); ok && time.Since(sent.(time.Time)) < oomExplains {
			det.event(m.Actor.ID, "kill", "", svc, at)
		}
	}
	return det.event(m.Actor.ID, string(m.Action), m.Actor.Attributes["exitCode"], svc, at)
}

// Started is a container somebody else started.
type Started struct {
	Name   string
	Labels map[string]string // with a few attributes of Docker's own
}

// Starts streams the starts of containers Zyphron does not manage until ctx ends.
func (d *Docker) Starts(ctx context.Context) <-chan Started {
	return follow(ctx, d, make(client.Filters).Add("event", "start"), func(m events.Message) (Started, bool) {
		a := m.Actor.Attributes
		return Started{Name: a["name"], Labels: a}, a[LabelManaged] != "true"
	})
}

// follow streams what want makes of Docker's container events until ctx ends,
// reconnecting to Docker after an error.
func follow[T any](ctx context.Context, d *Docker, f client.Filters, want func(events.Message) (T, bool)) <-chan T {
	out := make(chan T, 16)
	go func() {
		defer close(out)
		backoff := time.Second
		for ctx.Err() == nil {
			err := forward(ctx, d.cli.Events(ctx, client.EventsListOptions{Filters: f.Add("type", string(events.ContainerEventType))}), want, out)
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

func forward[T any](ctx context.Context, res client.EventsResult, want func(events.Message) (T, bool), out chan<- T) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-res.Err:
			return err
		case m := <-res.Messages:
			v, ok := want(m)
			if !ok {
				continue
			}
			select {
			case out <- v:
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
	return OOMKill{ID: id, Service: service, At: at}, true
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
