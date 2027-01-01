package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// Docker is a Runtime backed by the Docker Engine API.
type Docker struct {
	cli *client.Client
	// Scope, when set, is put on every container this runtime creates, and
	// List shows only containers with it (see LabelScope). Production leaves
	// it empty.
	Scope string
	// IPv6Network is created with IPv6 on: Caddy's, or every IPv6 visitor would
	// appear with Docker's gateway address.
	IPv6Network string

	// OnPull, when set, is told of every image fetched.
	OnPull func(image string)
	// OnUse is told of the image of every job.
	OnUse func(image string)

	callTimeout time.Duration // how long Docker may take to answer (default 30 s)

	ended sync.Map // container id -> when Signal killed it

	logMu     sync.Mutex
	logDriver string // the daemon's default log driver, once known
}

// NewDocker connects using the standard DOCKER_HOST environment.
func NewDocker() (*Docker, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Docker{cli: cli}, nil
}

// within bounds a call to Docker, which can hang without closing the
// connection: the agent must go on, and report it. work is time the call takes
// by itself, such as a stop's grace period.
func (d *Docker) within(ctx context.Context, work time.Duration) (context.Context, context.CancelFunc) {
	t := d.callTimeout
	if t == 0 {
		t = 30 * time.Second
	}
	return context.WithTimeout(ctx, t+work)
}

// slow is added for calls that wait for the disk or the container runtime.
func (d *Docker) slow() time.Duration {
	if d.callTimeout != 0 {
		return 0
	}
	return 90 * time.Second
}

// Close releases the client's resources.
func (d *Docker) Close() error { return d.cli.Close() }

func (d *Docker) List(ctx context.Context) ([]Observed, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	res, err := d.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]Observed, 0, len(res.Items))
	for _, s := range res.Items {
		if s.Labels[LabelScope] != d.Scope {
			continue
		}
		name := ""
		if len(s.Names) > 0 {
			name = strings.TrimPrefix(s.Names[0], "/")
		}
		o := Observed{
			ID: s.ID, Name: name, Image: s.Image, Labels: s.Labels,
			Running: s.State == container.StateRunning, State: string(s.State), Status: s.Status,
		}
		if o.Running {
			// When Docker cannot write a container's state (a full disk), it goes
			// on listing it as running after it ended, until its next start.
			in, err := d.cli.ContainerInspect(ctx, s.ID, client.ContainerInspectOptions{})
			if cerrdefs.IsNotFound(err) {
				continue // went away meanwhile
			}
			if st := in.Container.State; err == nil && st != nil && !st.Running {
				o.Running, o.State, o.Status = false, string(st.Status), fmt.Sprintf("Exited (%d)", st.ExitCode)
			}
		}
		if s.NetworkSettings != nil {
			o.Networks = slices.Sorted(maps.Keys(s.NetworkSettings.Networks))
		}
		out = append(out, o)
	}
	return out, nil
}

func (d *Docker) Pull(ctx context.Context, image string) error {
	resp, err := d.cli.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	defer func() { _ = resp.Close() }()
	if err := resp.Wait(ctx); err != nil {
		return fmt.Errorf("pull %s: %w", image, err)
	}
	_, _ = io.Copy(io.Discard, resp)
	if d.OnPull != nil {
		d.OnPull(image)
	}
	return nil
}

func (d *Docker) Create(ctx context.Context, c plan.Container, labels map[string]string) (string, error) {
	ctx, cancel := d.within(ctx, d.slow())
	defer cancel()
	if d.Scope != "" {
		scoped := make(map[string]string, len(labels)+1)
		for k, v := range labels {
			scoped[k] = v
		}
		scoped[LabelScope] = d.Scope
		labels = scoped
	}
	env := c.Env
	if c.EnvFile != "" {
		extra, err := readEnvFile(c.EnvFile)
		if err != nil {
			return "", fmt.Errorf("%s: env file: %w", c.Service, err)
		}
		env = make(map[string]string, len(c.Env)+len(extra))
		maps.Copy(env, c.Env)
		maps.Copy(env, extra)
	}
	cfg := &container.Config{
		Image:  c.Image,
		Env:    envList(env),
		Cmd:    c.Command,
		Labels: labels,
	}
	if c.Health != nil {
		cfg.Healthcheck = &container.HealthConfig{
			Test:     healthTest(c.Health.Cmd),
			Interval: time.Duration(c.Health.IntervalS) * time.Second,
			Timeout:  time.Duration(c.Health.TimeoutS) * time.Second,
			Retries:  c.Health.Retries,
		}
	}
	host := &container.HostConfig{
		LogConfig:     d.logConfig(ctx),
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyMode(c.Restart)},
		OomScoreAdj:   c.OOMScoreAdj,
		Sysctls:       c.Sysctls,
		Resources: container.Resources{
			Memory:   int64(c.MemoryMB) * 1024 * 1024,
			NanoCPUs: int64(c.CPUs * 1e9),
		},
	}
	if c.MemoryMB > 0 {
		// No swap beyond the limit (Docker's default allows as much again).
		host.MemorySwap = host.Memory
	}
	for _, o := range c.SecurityOpt {
		if o == "systempaths=unconfined" {
			// A docker CLI option, not an API one: it means no masked or read-only /proc paths.
			host.MaskedPaths, host.ReadonlyPaths = []string{}, []string{}
			continue
		}
		host.SecurityOpt = append(host.SecurityOpt, o)
	}
	for _, m := range c.Volumes {
		bind := m.Source + ":" + m.Target
		if m.ReadOnly {
			bind += ":ro"
		}
		host.Binds = append(host.Binds, bind)
	}
	if len(c.Ports) > 0 {
		cfg.ExposedPorts = network.PortSet{}
		host.PortBindings = network.PortMap{}
		for _, p := range c.Ports {
			proto := p.Proto
			if proto == "" {
				proto = "tcp"
			}
			port, err := network.ParsePort(strconv.Itoa(p.Container) + "/" + proto)
			if err != nil {
				return "", fmt.Errorf("service %s: port: %w", c.Service, err)
			}
			b := network.PortBinding{HostPort: strconv.Itoa(p.Host)}
			if p.HostIP != "" {
				ip, err := netip.ParseAddr(p.HostIP)
				if err != nil {
					return "", fmt.Errorf("service %s: host ip: %w", c.Service, err)
				}
				b.HostIP = ip
			}
			cfg.ExposedPorts[port] = struct{}{}
			host.PortBindings[port] = append(host.PortBindings[port], b)
		}
	}
	var netCfg *network.NetworkingConfig
	if len(c.Networks) > 0 {
		host.NetworkMode = container.NetworkMode(c.Networks[0])
		netCfg = &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{}}
		for i, n := range c.Networks {
			aliases := c.Aliases
			if len(aliases) == 0 {
				aliases = []string{c.Service}
			}
			ep := &network.EndpointSettings{Aliases: aliases}
			if i > 0 {
				ep.GwPriority = secondaryNetwork
			}
			netCfg.EndpointsConfig[n] = ep
		}
	}
	res, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: cfg, HostConfig: host, NetworkingConfig: netCfg, Name: c.Name,
	})
	if err != nil {
		return "", fmt.Errorf("create %s: %w", c.Name, err)
	}
	return res.ID, nil
}

func (d *Docker) Start(ctx context.Context, id string) error {
	ctx, cancel := d.within(ctx, d.slow())
	defer cancel()
	if _, err := d.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start %s: %w", id, err)
	}
	return nil
}

func (d *Docker) Stop(ctx context.Context, id string, timeout time.Duration) error {
	ctx, cancel := d.within(ctx, timeout)
	defer cancel()
	secs := int(timeout.Seconds())
	if _, err := d.cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &secs}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop %s: %w", id, err)
	}
	return nil
}

// Restart restarts a container in place: same container, same settings.
func (d *Docker) Restart(ctx context.Context, id string, timeout time.Duration) error {
	ctx, cancel := d.within(ctx, timeout+d.slow())
	defer cancel()
	secs := int(timeout.Seconds())
	if _, err := d.cli.ContainerRestart(ctx, id, client.ContainerRestartOptions{Timeout: &secs}); err != nil {
		return fmt.Errorf("restart %s: %w", id, err)
	}
	return nil
}

// Signal sends KILL, STOP or CONT to a container's first process, itself where
// it can: after `docker kill` Docker takes the container for stopped by its
// owner, and does not start it again when it crashes.
func (d *Docker) Signal(ctx context.Context, id, signal string) error {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	res, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect %s: %w", id, err)
	}
	if signal == "KILL" {
		d.ended.Store(res.Container.ID, time.Now()) // before it dies, or its death is taken for an OOM kill
	}
	if st := res.Container.State; st != nil && signalProcess(st.Pid, res.Container.ID, signal) {
		return nil
	}
	if _, err := d.cli.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: signal}); err != nil {
		return fmt.Errorf("send %s to %s: %w", signal, id, err)
	}
	return nil
}

// LocalImage is an image on this machine.
type LocalImage struct {
	ID      string
	Names   []string // tags and digests it is known by
	Size    int64
	Created time.Time
	Used    bool // by a container, running or not
}

// Images lists the machine's images.
func (d *Docker) Images(ctx context.Context) ([]LocalImage, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	cs, err := d.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	used := map[string]bool{}
	for _, c := range cs.Items {
		used[c.ImageID] = true
	}
	res, err := d.cli.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list images: %w", err)
	}
	out := make([]LocalImage, 0, len(res.Items))
	for _, i := range res.Items {
		// An untagged image keeps its digests, with <none> for a name that is gone.
		nameless := func(n string) bool { return strings.HasPrefix(n, "<none>") }
		out = append(out, LocalImage{ID: i.ID, Names: slices.DeleteFunc(append(slices.Clone(i.RepoTags), i.RepoDigests...), nameless),
			Size: i.Size, Created: time.Unix(i.Created, 0), Used: used[i.ID]})
	}
	return out, nil
}

// RemoveImage deletes a local image and returns its size (layers other images
// share are kept, so less may come free). Docker refuses one a container uses.
// An image that is already gone is no error.
func (d *Docker) RemoveImage(ctx context.Context, ref string) (int64, error) {
	ctx, cancel := d.within(ctx, d.slow())
	defer cancel()
	in, err := d.cli.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("inspect image %s: %w", ref, err)
	}
	if _, err := d.cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{PruneChildren: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return 0, fmt.Errorf("remove image %s: %w", ref, err)
	}
	return in.Size, nil
}

func (d *Docker) Remove(ctx context.Context, id string) error {
	ctx, cancel := d.within(ctx, d.slow())
	defer cancel()
	// RemoveVolumes deletes the container's anonymous volumes (an image's VOLUME);
	// named volumes are never removed this way.
	if _, err := d.cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove %s: %w", id, err)
	}
	return nil
}

func (d *Docker) EnsureNetwork(ctx context.Context, name string) error {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	if _, err := d.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{}); err == nil {
		return nil
	} else if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect network %s: %w", name, err)
	}
	labels := map[string]string{LabelManaged: "true"}
	if d.Scope != "" {
		labels[LabelScope] = d.Scope
	}
	opts := client.NetworkCreateOptions{Driver: "bridge", Labels: labels}
	if name == d.IPv6Network {
		on := true
		opts.EnableIPv6 = &on
	}
	_, err := d.cli.NetworkCreate(ctx, name, opts)
	if err != nil && opts.EnableIPv6 != nil && !cerrdefs.IsConflict(err) {
		opts.EnableIPv6 = nil // a host with IPv6 turned off has no IPv6 visitors either
		_, err = d.cli.NetworkCreate(ctx, name, opts)
	}
	if err != nil && !cerrdefs.IsConflict(err) {
		if strings.Contains(err.Error(), "address pools") {
			err = fmt.Errorf("%w (Docker has no free subnet: add default-address-pools to /etc/docker/daemon.json, see docs/INSTALL.md)", err)
		}
		return fmt.Errorf("create network %s: %w", name, err)
	}
	return nil
}

// secondaryNetwork is the gateway priority of every network but a container's
// first: its default route and published ports stay on the first one, whatever
// the names (Docker 28 and later; older ones go by name).
const secondaryNetwork = -1

// ManagedNetworks implements Networker.
func (d *Docker) ManagedNetworks(ctx context.Context) ([]string, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	res, err := d.cli.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("label", LabelManaged+"=true")})
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	var out []string
	for _, n := range res.Items {
		if n.Labels[LabelScope] == d.Scope {
			out = append(out, n.Name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// Disconnect implements Networker; not attached is not an error.
func (d *Docker) Disconnect(ctx context.Context, network, id string) error {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	if _, err := d.cli.NetworkDisconnect(ctx, network, client.NetworkDisconnectOptions{Container: id}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("disconnect %s from %s: %w", id, network, err)
	}
	return nil
}

func (d *Docker) RemoveNetwork(ctx context.Context, name string) error {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	if _, err := d.cli.NetworkRemove(ctx, name, client.NetworkRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove network %s: %w", name, err)
	}
	return nil
}

// HasImage reports whether image is present locally.
func (d *Docker) HasImage(ctx context.Context, image string) (bool, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	if _, err := d.cli.ImageInspect(ctx, image); err != nil {
		if cerrdefs.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// HasVolume reports whether the named volume exists.
func (d *Docker) HasVolume(ctx context.Context, name string) (bool, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	if _, err := d.cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); err != nil {
		if cerrdefs.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect volume %s: %w", name, err)
	}
	return true, nil
}

func (d *Docker) Healthy(ctx context.Context, id string) (bool, error) {
	ctx, cancel := d.within(ctx, 0)
	defer cancel()
	res, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", id, err)
	}
	return healthyState(res.Container.State, res.Container.RestartCount, time.Now()), nil
}

// stableAfterRestart is how long a container without a health check must run
// after a crash to count as healthy again. Docker never resets the restart
// count of a running container, so the count alone cannot tell a crash last
// month from a restart loop.
const stableAfterRestart = 30 * time.Second

// healthyState decides health from Docker's state. With a health check its
// result counts. Without one: running, and either never restarted (callers
// also require it to hold for a settle period) or up for stableAfterRestart
// since the last restart.
func healthyState(st *container.State, restarts int, now time.Time) bool {
	if st == nil || !st.Running {
		return false
	}
	if st.Health != nil && st.Health.Status != container.NoHealthcheck {
		return st.Health.Status == container.Healthy
	}
	if st.Restarting {
		return false
	}
	if restarts == 0 {
		return true
	}
	started, err := time.Parse(time.RFC3339Nano, st.StartedAt)
	return err == nil && now.Sub(started) >= stableAfterRestart
}

// logConfig bounds a new container's log on disk.
func (d *Docker) logConfig(ctx context.Context) container.LogConfig {
	d.logMu.Lock()
	defer d.logMu.Unlock()
	if d.logDriver == "" {
		// An error leaves the daemon's defaults; the next container asks again.
		if res, err := d.cli.Info(ctx, client.InfoOptions{}); err == nil {
			d.logDriver = res.Info.LoggingDriver
		}
	}
	return logLimits(d.logDriver)
}

// logLimits caps Docker's json-file logs, which otherwise grow until the disk
// is full, at 50 MB a container. Other drivers rotate or ship logs
// themselves and stay as the host's owner set them.
func logLimits(driver string) container.LogConfig {
	if driver != "json-file" {
		return container.LogConfig{}
	}
	return container.LogConfig{Type: driver, Config: map[string]string{"max-size": "10m", "max-file": "5"}}
}

// readEnvFile reads KEY=VALUE lines; blank lines and # comments are skipped.
func readEnvFile(path string) (map[string]string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // set only by system components (plan.Validate)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" {
			return nil, errors.New("want KEY=VALUE lines")
		}
		env[k] = v
	}
	return env, nil
}

func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// DataRoot is the host directory of Docker's images, containers and volumes.
func (d *Docker) DataRoot(ctx context.Context) (string, error) {
	res, err := d.cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return "", err
	}
	return res.Info.DockerRootDir, nil
}

// healthTest is a health check's command as Docker wants it: it runs none that
// does not begin with one of its words, and does not say so.
func healthTest(cmd []string) []string {
	if len(cmd) == 0 || cmd[0] == "CMD" || cmd[0] == "CMD-SHELL" || cmd[0] == "NONE" {
		return cmd
	}
	return append([]string{"CMD"}, cmd...)
}
