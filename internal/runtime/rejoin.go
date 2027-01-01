package runtime

import (
	"context"
	"errors"
	"slices"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Rejoin attaches o to the networks of c it is no longer on: nobody reaches it
// without them, and a restart does not bring them back.
func Rejoin(ctx context.Context, rt Runtime, o Observed, c plan.Container) error {
	nw, ok := rt.(Networker)
	if !ok {
		return nil
	}
	aliases := c.Aliases
	if len(aliases) == 0 {
		aliases = []string{c.Service}
	}
	var errs []error
	for _, n := range c.Networks {
		if slices.Contains(o.Networks, n) {
			continue
		}
		if err := rt.EnsureNetwork(ctx, n); err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, nw.Connect(ctx, n, o.ID, aliases...))
	}
	return errors.Join(errs...)
}
