// Package runtime is the agent's only way to touch containers. The interface is
// narrow on purpose so the reconciler can be tested against a fake.
package runtime

import (
	"context"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Observed is a container as the runtime reports it.
type Observed struct {
	ID      string
	Name    string
	Image   string
	Labels  map[string]string
	Running bool
}

// Runtime manages containers and networks. List returns every container on the
// host, managed or not; deciding what to touch is the caller's job.
type Runtime interface {
	List(ctx context.Context) ([]Observed, error)
	Pull(ctx context.Context, image string) error
	HasImage(ctx context.Context, image string) (bool, error)
	Create(ctx context.Context, c plan.Container, labels map[string]string) (id string, err error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string, timeout time.Duration) error
	Remove(ctx context.Context, id string) error
	EnsureNetwork(ctx context.Context, name string) error
	RemoveNetwork(ctx context.Context, name string) error
	// Healthy reports whether a container is ready: its health check passes, or
	// it is running when it has no health check.
	Healthy(ctx context.Context, id string) (bool, error)
}
