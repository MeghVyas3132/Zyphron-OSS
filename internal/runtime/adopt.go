package runtime

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Inspected is a container in full: what adopting it records, and what the
// agent compares later to notice drift.
type Inspected struct {
	ID       string
	Name     string
	Image    string // as configured (a tag)
	ImageID  string // the image it runs (sha256:...)
	Env      []string
	Mounts   []string // source:destination[:ro], sorted
	Networks []string // sorted
	Ports    []string // hostIP:hostPort->port/proto, sorted
	Labels   map[string]string
	Restart  string
	MemoryMB int
	CPUs     float64
	Running  bool
	Health   string // healthy, unhealthy, starting, or "" without a check
	Started  time.Time
}

// Adopter is what the agent needs for containers it did not create and must
// never restart: look at them, connect them, change their limits live.
type Adopter interface {
	Inspect(ctx context.Context, ref string) (Inspected, error)
	Connect(ctx context.Context, network, id string) error
	Update(ctx context.Context, id string, memoryMB int, cpus float64, restart string) error
}

// ErrNoContainer is a container that does not exist.
var ErrNoContainer = fmt.Errorf("no such container")

// Inspect returns the container named or identified by ref.
func (d *Docker) Inspect(ctx context.Context, ref string) (Inspected, error) {
	res, err := d.cli.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return Inspected{}, fmt.Errorf("%s: %w", ref, ErrNoContainer)
	}
	if err != nil {
		return Inspected{}, fmt.Errorf("inspect %s: %w", ref, err)
	}
	c := res.Container
	in := Inspected{ID: c.ID, Name: strings.TrimPrefix(c.Name, "/"), ImageID: c.Image}
	if c.Config != nil {
		in.Image, in.Env, in.Labels = c.Config.Image, slices.Sorted(slices.Values(c.Config.Env)), c.Config.Labels
	}
	for _, m := range c.Mounts {
		src := m.Source
		if m.Name != "" {
			src = m.Name
		}
		s := src + ":" + m.Destination
		if !m.RW {
			s += ":ro"
		}
		in.Mounts = append(in.Mounts, s)
	}
	slices.Sort(in.Mounts)
	if c.NetworkSettings != nil {
		for n := range c.NetworkSettings.Networks {
			in.Networks = append(in.Networks, n)
		}
		for port, binds := range c.NetworkSettings.Ports {
			for _, b := range binds {
				in.Ports = append(in.Ports, fmt.Sprintf("%s:%s->%s", b.HostIP, b.HostPort, port))
			}
		}
	}
	slices.Sort(in.Networks)
	slices.Sort(in.Ports)
	if hc := c.HostConfig; hc != nil {
		in.Restart = string(hc.RestartPolicy.Name)
		in.MemoryMB = int(hc.Memory / (1024 * 1024))
		in.CPUs = float64(hc.NanoCPUs) / 1e9
	}
	if st := c.State; st != nil {
		in.Running = st.Running
		if st.Health != nil && st.Health.Status != container.NoHealthcheck {
			in.Health = string(st.Health.Status)
		}
		in.Started, _ = time.Parse(time.RFC3339Nano, st.StartedAt)
	}
	return in, nil
}

// Connect attaches container id to network; already attached is not an error.
func (d *Docker) Connect(ctx context.Context, network, id string) error {
	in, err := d.Inspect(ctx, id)
	if err != nil {
		return err
	}
	if slices.Contains(in.Networks, network) {
		return nil
	}
	if _, err := d.cli.NetworkConnect(ctx, network, client.NetworkConnectOptions{Container: id}); err != nil {
		return fmt.Errorf("connect %s to %s: %w", id, network, err)
	}
	return nil
}

// Update changes a running container's limits and restart policy in place.
// A zero limit or empty policy leaves the container's own (Docker ignores
// zero values in an update).
func (d *Docker) Update(ctx context.Context, id string, memoryMB int, cpus float64, restart string) error {
	opts := client.ContainerUpdateOptions{Resources: &container.Resources{NanoCPUs: int64(cpus * 1e9)}}
	if memoryMB != 0 {
		mem := int64(memoryMB) * 1024 * 1024
		opts.Resources.Memory, opts.Resources.MemorySwap = mem, mem
	}
	if restart != "" {
		opts.RestartPolicy = &container.RestartPolicy{Name: container.RestartPolicyMode(restart)}
	}
	if _, err := d.cli.ContainerUpdate(ctx, id, opts); err != nil {
		return fmt.Errorf("update %s: %w", id, err)
	}
	return nil
}
