package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// KindDockerCrashed says that Docker went away and what was started again.
const KindDockerCrashed = "host.docker_crashed"

type outageSource interface {
	runtime.Runtime
	Inspect(ctx context.Context, ref string) (runtime.Inspected, error)
	Outages(ctx context.Context) <-chan time.Time
}

// reviver starts what a crash of Docker ended. Docker ends the containers that
// outlived it when it comes back, and then takes those with the policy
// unless-stopped for stopped by hand: a database would stay down until
// somebody starts it.
type reviver struct {
	rt    outageSource
	log   *slog.Logger
	every time.Duration // between looks (default 2 s)
}

// reviveLooks is how often it looks after Docker is back, which may still be
// busy ending containers.
const reviveLooks = 8

// revive looks after Docker came back; it was gone since.
func (r *reviver) revive(ctx context.Context, since time.Time) []release.Event {
	if r.every == 0 {
		r.every = 2 * time.Second
	}
	var started, failed []string
	tried := map[string]int{}
	for look := range reviveLooks {
		if look > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(r.every):
			}
		}
		cs, err := r.rt.List(ctx)
		if err != nil {
			continue
		}
		for _, o := range cs {
			if slices.Contains(started, o.Name) || !r.ended(ctx, o, since) {
				continue
			}
			tried[o.Name]++
			if err := r.rt.Start(ctx, o.ID); err != nil {
				r.log.Error("start again after Docker crashed", "container", o.Name, "err", err)
				if tried[o.Name] == 1 {
					failed = append(failed, o.Name)
				}
				continue
			}
			started = append(started, o.Name)
			failed = slices.DeleteFunc(failed, func(n string) bool { return n == o.Name })
		}
	}
	if len(started)+len(failed) == 0 {
		return nil // Docker brought everything back itself
	}
	msg := "Docker stopped unexpectedly and ended containers it did not start again."
	if len(started) > 0 {
		msg += " Started by Zyphron: " + strings.Join(started, ", ") + "."
	}
	if len(failed) > 0 {
		msg += " These do not start: " + strings.Join(failed, ", ") + ". See docker logs on the server."
	}
	r.log.Warn(msg)
	return []release.Event{{ID: fmt.Sprintf("docker-crashed-%d", since.Unix()), Service: "host", Kind: KindDockerCrashed,
		At: time.Now().UTC(), Message: msg}}
}

// ended reports whether o is one the crash ended: it is to run always, and it
// ended after Docker went away. What somebody stopped ended before. An app's
// versions are left out: the release machine knows which of them are to run.
func (r *reviver) ended(ctx context.Context, o runtime.Observed, since time.Time) bool {
	if o.Running || o.State == "restarting" || o.State == "paused" || o.Labels[runtime.LabelJob] != "" || o.Labels[LabelRelease] != "" {
		return false
	}
	in, err := r.rt.Inspect(ctx, o.ID)
	return err == nil && !in.Running && (in.Restart == "always" || in.Restart == "unless-stopped") && !in.Finished.Before(since)
}
