package runtime

import (
	"context"
	"time"

	"github.com/moby/moby/client"
)

// Outages tells, each time Docker answers again after it went away (a crash, a
// restart), when it went. A connection that is open all the time notices also
// one that takes a second.
func (d *Docker) Outages(ctx context.Context) <-chan time.Time {
	out := make(chan time.Time)
	go func() {
		defer close(out)
		answers := func() bool {
			pctx, cancel := d.within(ctx, 0)
			defer cancel()
			_, err := d.cli.Ping(pctx, client.PingOptions{})
			return err == nil
		}
		wait := func() bool { // for Docker to answer
			for !answers() {
				select {
				case <-ctx.Done():
					return false
				case <-time.After(500 * time.Millisecond):
				}
			}
			return true
		}
		for wait() {
			res := d.cli.Events(ctx, client.EventsListOptions{Filters: make(client.Filters).Add("type", "daemon")})
			for open := true; open; {
				select {
				case <-ctx.Done():
					return
				case err := <-res.Err:
					_ = err // whatever it was, the connection is gone
					open = false
				case <-res.Messages:
				}
			}
			since := time.Now()
			if !wait() {
				return
			}
			select {
			case out <- since:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
