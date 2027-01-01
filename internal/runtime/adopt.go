package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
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
	Finished time.Time // when it last ended; zero: never
	// Command and Entrypoint are the container's own; Exposed its exposed
	// ports ("8080/tcp", sorted). For a Compose import.
	Command    []string
	Entrypoint []string
	Exposed    []string
	User       string
	WorkingDir string
	Aliases    []string // its own DNS names, without its name and id, sorted
	// Special are settings a Zyphron service has no word for, such as
	// "privileged", in words for people.
	Special []string
	// Lost are the lesser ones: a service runs without them, and is told so.
	Lost []string
	// Hardened is no-new-privileges, which a service does not set either.
	Hardened   bool
	StopSignal string
	HealthTest []string
}

// ImageDefaults is what an image sets itself: a container's settings equal
// to these were not chosen by whoever ran it.
type ImageDefaults struct {
	Command    []string
	Entrypoint []string
	Env        []string
	User       string
	WorkingDir string
	StopSignal string
	Health     []string // its health check
}

// Adopter is what the agent needs for containers it did not create and must
// never restart: look at them, connect them, change their limits live.
type Adopter interface {
	Inspect(ctx context.Context, ref string) (Inspected, error)
	Connect(ctx context.Context, network, id string, aliases ...string) error
	Update(ctx context.Context, id string, memoryMB int, cpus float64, restart string) error
}

// ErrNoContainer is a container that does not exist.
var ErrNoContainer = fmt.Errorf("no such container")

// Inspect returns the container named or identified by ref.
func (d *Docker) Inspect(ctx context.Context, ref string) (Inspected, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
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
		in.Command, in.Entrypoint = c.Config.Cmd, c.Config.Entrypoint
		in.User, in.WorkingDir = c.Config.User, c.Config.WorkingDir
		for p := range c.Config.ExposedPorts {
			in.Exposed = append(in.Exposed, p.String())
		}
		slices.Sort(in.Exposed)
	}
	for _, m := range c.Mounts {
		if m.Type == mount.TypeTmpfs || m.Source == "" && m.Name == "" {
			continue // special names it
		}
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
		for n, ep := range c.NetworkSettings.Networks {
			in.Networks = append(in.Networks, n)
			if ep == nil {
				continue
			}
			for _, a := range ep.Aliases {
				if a != in.Name && !strings.HasPrefix(c.ID, a) {
					in.Aliases = append(in.Aliases, a)
				}
			}
		}
		slices.Sort(in.Aliases)
		in.Aliases = slices.Compact(in.Aliases)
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
		in.Special, in.Hardened = special(hc)
		in.Lost = lost(c.Config, hc, c.ID)
		if c.Config != nil {
			in.StopSignal = c.Config.StopSignal
			if t := c.Config.StopTimeout; t != nil && *t > stopSeconds {
				in.Special = append(in.Special, fmt.Sprintf("stop_grace_period %ds", *t))
			}
			if h := c.Config.Healthcheck; h != nil {
				in.HealthTest = h.Test
			}
		}
	}
	if st := c.State; st != nil {
		in.Running = st.Running
		if st.Health != nil && st.Health.Status != container.NoHealthcheck {
			in.Health = string(st.Health.Status)
		}
		in.Started, _ = time.Parse(time.RFC3339Nano, st.StartedAt)
		in.Finished, _ = time.Parse(time.RFC3339Nano, st.FinishedAt)
	}
	return in, nil
}

// special lists what hc sets that plan.Container cannot, and whether the
// container may not gain privileges.
func special(hc *container.HostConfig) (out []string, hardened bool) {
	add := func(set bool, what string) {
		if set {
			out = append(out, what)
		}
	}
	add(hc.Privileged, "privileged")
	add(hc.PidMode != "", "pid "+string(hc.PidMode))
	add(hc.IpcMode != "" && !hc.IpcMode.IsPrivate() && hc.IpcMode != "shareable", "ipc "+string(hc.IpcMode))
	add(hc.UTSMode != "", "uts "+string(hc.UTSMode))
	add(hc.UsernsMode != "", "userns "+string(hc.UsernsMode))
	add(hc.NetworkMode.IsHost() || hc.NetworkMode.IsContainer() || hc.NetworkMode.IsNone(), "network "+string(hc.NetworkMode))
	add(len(hc.ExtraHosts) > 0, "extra_hosts "+strings.Join(hc.ExtraHosts, " "))
	add(len(hc.DNS)+len(hc.DNSSearch)+len(hc.DNSOptions) > 0, "its own DNS servers")
	add(len(hc.Links) > 0, "links")
	add(len(hc.Devices)+len(hc.DeviceRequests)+len(hc.DeviceCgroupRules) > 0, "devices")
	add(len(hc.CapAdd) > 0, "cap_add "+strings.Join(hc.CapAdd, " "))
	add(len(hc.CapDrop) > 0, "cap_drop "+strings.Join(hc.CapDrop, " "))
	add(len(hc.GroupAdd) > 0, "group_add "+strings.Join(hc.GroupAdd, " "))
	add(hc.ReadonlyRootfs, "read_only")
	add(len(hc.Tmpfs) > 0 || slices.ContainsFunc(hc.Mounts, func(m mount.Mount) bool { return m.Type == mount.TypeTmpfs }), "tmpfs")
	add(slices.ContainsFunc(hc.Mounts, func(m mount.Mount) bool { return m.VolumeOptions != nil && m.VolumeOptions.Subpath != "" }), "a volume's subpath")
	add(len(hc.Sysctls) > 0, "sysctls")
	add(len(hc.Ulimits) > 0, "ulimits")
	add(hc.ShmSize != 0 && hc.ShmSize != 64<<20, "shm_size")
	for _, o := range hc.SecurityOpt {
		if o == "no-new-privileges" || o == "no-new-privileges:true" || o == "no-new-privileges=true" {
			hardened = true
			continue
		}
		out = append(out, "security_opt "+o)
	}
	return out, hardened
}

// stopSeconds is what every version of a service gets to finish its work.
const stopSeconds = 30

// lost lists what a service does without, though it mostly runs as well.
func lost(c *container.Config, hc *container.HostConfig, id string) (out []string) {
	add := func(set bool, what string) {
		if set {
			out = append(out, what)
		}
	}
	add(hc.Init != nil && *hc.Init, "init")
	add(hc.PidsLimit != nil && *hc.PidsLimit > 0, "pids_limit")
	add(hc.CpusetCpus != "", "cpuset")
	add(hc.OomScoreAdj != 0, "oom_score_adj")
	if c != nil {
		add(c.Hostname != "" && !strings.HasPrefix(id, c.Hostname), "hostname "+c.Hostname)
		add(c.Tty || c.OpenStdin, "terminal (tty, stdin_open)")
	}
	return out
}

// MemoryMB is what container id uses now, without what the kernel can drop.
func (d *Docker) MemoryMB(ctx context.Context, id string) (int, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	res, err := d.cli.ContainerStats(ctx, id, client.ContainerStatsOptions{})
	if err != nil {
		return 0, fmt.Errorf("memory of %s: %w", id, err)
	}
	defer func() { _ = res.Body.Close() }()
	var st container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
		return 0, fmt.Errorf("memory of %s: %w", id, err)
	}
	return int((st.MemoryStats.Usage - min(st.MemoryStats.Usage, st.MemoryStats.Stats["inactive_file"])) >> 20), nil //nolint:gosec // megabytes
}

// Connect attaches container id to network; already attached is not an error.
// The container's default route and published ports stay where they are: were
// they to move to the new network, its open connections would break.
func (d *Docker) Connect(ctx context.Context, name, id string, aliases ...string) error {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	in, err := d.Inspect(ctx, id)
	if err != nil {
		return err
	}
	if slices.Contains(in.Networks, name) {
		return nil
	}
	if len(aliases) == 0 && in.Labels[LabelManaged] == "true" && in.Labels[LabelRelease] == "" && in.Labels[LabelService] != "" {
		aliases = []string{in.Labels[LabelService]} // as when it is created on the network
	}
	if _, err := d.cli.NetworkConnect(ctx, name, client.NetworkConnectOptions{Container: id,
		EndpointConfig: &network.EndpointSettings{GwPriority: secondaryNetwork, Aliases: aliases}}); err != nil {
		return fmt.Errorf("connect %s to %s: %w", id, name, err)
	}
	return nil
}

// Update changes a running container's limits and restart policy in place.
// A zero limit or empty policy leaves the container's own (Docker ignores
// zero values in an update).
func (d *Docker) Update(ctx context.Context, id string, memoryMB int, cpus float64, restart string) error {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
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

// ImageDefaults returns the command, entrypoint and env image sets.
func (d *Docker) ImageDefaults(ctx context.Context, image string) (ImageDefaults, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	res, err := d.cli.ImageInspect(ctx, image)
	if err != nil {
		return ImageDefaults{}, fmt.Errorf("inspect image %s: %w", image, err)
	}
	if res.Config == nil {
		return ImageDefaults{}, nil
	}
	var health []string
	if h := res.Config.Healthcheck; h != nil {
		health = h.Test
	}
	return ImageDefaults{StopSignal: res.Config.StopSignal, Health: health, Command: res.Config.Cmd, Entrypoint: res.Config.Entrypoint, Env: res.Config.Env,
		User: res.Config.User, WorkingDir: res.Config.WorkingDir}, nil
}
