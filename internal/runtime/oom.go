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
// reconnecting to Docker after an error.
func (d *Docker) OOMKills(ctx context.Context) <-chan OOMKill {
	out := make(chan OOMKill, 16)
	go func() {
		defer close(out)
		backoff := time.Second
		for ctx.Err() == nil {
			res := d.cli.Events(ctx, client.EventsListOptions{Filters: make(client.Filters).
				Add("type", string(events.ContainerEventType)).Add("event", "oom").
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
			select {
			case out <- OOMKill{Service: svc, At: at}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}
