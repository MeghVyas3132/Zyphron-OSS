package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// readExisting is an app Zyphron did not start, with all it runs with: what an
// import needs.
func readExisting(ctx context.Context, rt runtime.Runtime, app string) plan.Answer {
	src, ok := rt.(compose.Source)
	if !ok {
		return plan.Answer{Error: "this agent cannot read containers"}
	}
	found, err := compose.Read(ctx, src, app)
	if err != nil {
		return plan.Answer{Error: err.Error()}
	}
	b, err := json.Marshal(found)
	if err != nil {
		return plan.Answer{Error: err.Error()}
	}
	return plan.Answer{Found: b}
}

const (
	stopTime = time.Minute     // what a container gets to finish its work
	stopWait = 8 * time.Second // an answer waits this long for it
)

// power stops or starts a container the owner names. It never touches one of
// Zyphron's own: the plan decides about those.
func power(ctx context.Context, rt runtime.Runtime, q plan.PowerAsk) error {
	cs, err := rt.List(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(cs, func(o runtime.Observed) bool { return o.Name == q.Container })
	if q.Container == "" || i < 0 {
		return fmt.Errorf("no container %q on this server", q.Container)
	}
	if compose.App(cs[i]) == "" {
		return errors.New("Zyphron runs this container itself: change its service instead") //nolint:staticcheck // a name
	}
	if q.Start {
		return rt.Start(ctx, cs[i].ID)
	}
	for _, a := range q.Adopted {
		if cs[i].ID == a.ID || isAdopted(a, runtime.Started{Name: cs[i].Name, Labels: cs[i].Labels}) {
			return fmt.Errorf("it is %s, adopted by the project %s: release it there first", a.Name, a.Project)
		}
	}
	// Docker starts one with the policy "always" again when it starts itself.
	if a, ok := rt.(runtime.Adopter); ok {
		in, err := a.Inspect(ctx, cs[i].ID)
		if err != nil {
			return err
		}
		if in.Restart == "always" {
			if err := a.Update(ctx, cs[i].ID, 0, 0, "unless-stopped"); err != nil {
				return err
			}
		}
	}
	done := make(chan error, 1)
	go func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTime+30*time.Second)
		defer cancel()
		done <- rt.Stop(sctx, cs[i].ID, stopTime)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(stopWait):
		return nil // it is finishing its work; its page shows when it is gone
	}
}
