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
	State   string // running, exited, restarting, ...
	Status  string // the same in Docker's words, with since when and health
	// Networks it is attached to, also while stopped (sorted).
	Networks []string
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

// Networker attaches running containers to networks and lists the networks
// Zyphron made (for Caddy, which joins every project's network).
type Networker interface {
	// Connect attaches container id to network without moving its default
	// route or published ports; already attached is not an error. Others on the
	// network find it by aliases too (none: as its labels say).
	Connect(ctx context.Context, network, id string, aliases ...string) error
	Disconnect(ctx context.Context, network, id string) error
	// ManagedNetworks are the networks EnsureNetwork created.
	ManagedNetworks(ctx context.Context) ([]string, error)
	RemoveNetwork(ctx context.Context, name string) error
}
