package resources

import (
	"context"
	"fmt"
	"strconv"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// BallastName is the ballast container's name.
const BallastName = "zyphron-ballast"

// labelBallast marks the ballast container with the bytes it holds. It is not
// a managed container: the reconciler never touches it, the Ballast does.
const labelBallast = "art.zyphron.ballast-bytes"

// ballastImage runs the agent's own (static) binary, mounted read-only.
const ballastImage = "alpine:3.22"

// BallastRuntime is the part of the container runtime the ballast uses.
type BallastRuntime interface {
	List(ctx context.Context) ([]runtime.Observed, error)
	HasImage(ctx context.Context, image string) (bool, error)
	Pull(ctx context.Context, image string) error
	Create(ctx context.Context, c plan.Container, labels map[string]string) (string, error)
	Start(ctx context.Context, id string) error
	Remove(ctx context.Context, id string) error
}

// Ballast keeps host memory use above a floor (FloorPercent of total) by
// holding the difference in one container, for hosts that reclaim idle
// machines (Oracle's Always Free). Off at 0, the default. It shrinks as real
// use grows and goes away under memory pressure; the kernel kills it first.
type Ballast struct {
	Runtime      BallastRuntime
	FloorPercent int
	Binary       string // the agent's binary on the host, run as `zyphron ballast <bytes>`
}

const (
	ballastStep    = 64 << 20  // sizes are multiples of 64 MB
	ballastMinMove = 256 << 20 // smaller changes keep the running ballast
)

// Size is the ballast for a host with total and available memory while the
// ballast holds current: max(0, floor - real use), down to a multiple of 64 MB,
// and nothing when under 10 % is available.
func (b Ballast) Size(total, available, current uint64) uint64 {
	if b.FloorPercent <= 0 || total == 0 || available*100 < total*lowPercent {
		return 0
	}
	used := total - min(available, total)
	real := used - min(current, used)
	floor := total * uint64(b.FloorPercent) / 100
	if real >= floor {
		return 0
	}
	return (floor - real) / ballastStep * ballastStep
}

// Current is the bytes the running ballast holds (0 without one).
func (b Ballast) Current(ctx context.Context) (uint64, error) {
	obs, err := b.Runtime.List(ctx)
	if err != nil {
		return 0, err
	}
	for _, o := range obs {
		if v, ok := o.Labels[labelBallast]; ok && o.Running {
			n, _ := strconv.ParseUint(v, 10, 64)
			return n, nil
		}
	}
	return 0, nil
}

// Apply makes the ballast hold size bytes: it removes it at 0 and recreates it
// only when the size moves by 256 MB or more.
func (b Ballast) Apply(ctx context.Context, size uint64) error {
	obs, err := b.Runtime.List(ctx)
	if err != nil {
		return err
	}
	var have []runtime.Observed
	for _, o := range obs {
		if _, ok := o.Labels[labelBallast]; ok {
			have = append(have, o)
		}
	}
	if len(have) == 1 && have[0].Running && size > 0 {
		cur, _ := strconv.ParseUint(have[0].Labels[labelBallast], 10, 64)
		if diff := max(cur, size) - min(cur, size); diff < ballastMinMove {
			return nil
		}
	}
	for _, o := range have {
		if err := b.Runtime.Remove(ctx, o.ID); err != nil {
			return fmt.Errorf("remove ballast: %w", err)
		}
	}
	if size == 0 {
		return nil
	}
	if ok, err := b.Runtime.HasImage(ctx, ballastImage); err != nil {
		return err
	} else if !ok {
		if err := b.Runtime.Pull(ctx, ballastImage); err != nil {
			return err
		}
	}
	c := plan.Container{Service: BallastName, Name: BallastName, Image: ballastImage,
		Command:  []string{"/zyphron", "ballast", strconv.FormatUint(size, 10)},
		Volumes:  []plan.Mount{{Source: b.Binary, Target: "/zyphron", ReadOnly: true}},
		MemoryMB: int(size>>20) + 16, OOMScoreAdj: 1000, Restart: "no"} //nolint:gosec // sizes are far below MaxInt
	id, err := b.Runtime.Create(ctx, c, map[string]string{labelBallast: strconv.FormatUint(size, 10)})
	if err != nil {
		return fmt.Errorf("create ballast: %w", err)
	}
	return b.Runtime.Start(ctx, id)
}

// Tick sizes the ballast from h's memory (its own share excluded) and applies it.
func (b Ballast) Tick(ctx context.Context, h Host) error {
	if b.FloorPercent <= 0 {
		return b.Apply(ctx, 0)
	}
	total, avail, err := h.Memory()
	if err != nil {
		return err
	}
	cur, err := b.Current(ctx)
	if err != nil {
		return err
	}
	return b.Apply(ctx, b.Size(total, avail, cur))
}
