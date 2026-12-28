package agent

import (
	"context"
	"errors"
	"slices"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/observe"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// DefaultEdge is Caddy's component in system.yaml.
const DefaultEdge = "zyphron-caddy"

func isEdge(o runtime.Observed, edge string) bool {
	return o.Name == edge || (o.Labels[LabelService] == edge && o.Labels[LabelSystem] == "true")
}

// joinsAll are the containers that reach into every project: Caddy, and the
// collector apps send their telemetry to while monitoring is on.
func joinsAll(o runtime.Observed, edge string) bool {
	return isEdge(o, edge) || o.Labels[LabelManaged] == "true" && o.Labels[LabelRelease] == "" && o.Labels[LabelService] == observe.Collector
}

// connectEdge attaches the running Caddy to every project network, so it
// reaches containers that share no network with each other.
func connectEdge(ctx context.Context, rt runtime.Runtime, edge string, networks []string) error {
	nw, ok := rt.(runtime.Networker)
	if !ok || len(networks) == 0 {
		return nil
	}
	obs, err := rt.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range obs {
		if !o.Running || !joinsAll(o, edge) {
			continue
		}
		for _, n := range networks {
			if !slices.Contains(o.Networks, n) {
				errs = append(errs, nw.Connect(ctx, n, o.ID))
			}
		}
	}
	return errors.Join(errs...)
}

// pruneNetworks removes the networks Zyphron made that p no longer names and
// no container (a stopped one included) is on, once Caddy has left them.
// Docker has room for only about thirty networks by default.
func pruneNetworks(ctx context.Context, rt runtime.Runtime, edge string, p plan.Plan) error {
	nw, ok := rt.(runtime.Networker)
	if !ok {
		return nil
	}
	have, err := nw.ManagedNetworks(ctx)
	if err != nil {
		return err
	}
	wanted := networks(p)
	for _, s := range p.Services {
		for _, v := range []*plan.Version{s.Stable, s.Candidate} {
			if v != nil {
				wanted = append(wanted, v.Container.Networks...)
			}
		}
	}
	for _, a := range p.Adopted {
		wanted = append(wanted, a.Networks...)
	}
	have = slices.DeleteFunc(have, func(n string) bool { return slices.Contains(wanted, n) })
	if len(have) == 0 {
		return nil
	}
	obs, err := rt.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range have {
		var edges []string
		used := false
		for _, o := range obs {
			switch {
			case !slices.Contains(o.Networks, n):
			case joinsAll(o, edge):
				edges = append(edges, o.ID)
			default:
				used = true
			}
		}
		if used {
			continue
		}
		for _, id := range edges {
			errs = append(errs, nw.Disconnect(ctx, n, id))
		}
		errs = append(errs, nw.RemoveNetwork(ctx, n))
	}
	return errors.Join(errs...)
}
