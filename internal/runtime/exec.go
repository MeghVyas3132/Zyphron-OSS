package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// LabelJob marks short-lived job containers. The reconciler ignores them.
const LabelJob = "zyphron.job"

// The jobs that are an app's own.
const (
	LabelCron    = "zyphron.cron"            // <service id>/<job name>
	LabelCommand = "zyphron.release-command" // <service id>/<release>
)

// Job is a container run once to completion, such as a backup.
type Job struct {
	Image   string
	Cmd     []string
	Env     map[string]string
	Binds   []string     // "host:container[:ro]"; Docker creates a missing host path
	Mounts  []plan.Mount // host paths that must exist: a missing one is an error
	User    string       // "uid:gid"; empty means the image default
	Network string
	// Networks are joined too, before the job starts (Network is the first).
	Networks []string
	Workdir  string
	// Limits; zero means none. CPUShares is the cgroup CPU weight relative to
	// containers' default 1024: lower yields to live apps under contention.
	MemoryMB  int
	CPUs      float64
	CPUShares int64
	Pids      int64             // most processes at once (a fork bomb stops here)
	Labels    map[string]string // added to the job label
	// SecurityOpt are Docker security options, e.g. no-new-privileges:true.
	SecurityOpt []string
	NoLog       bool // Docker keeps no copy of its output (a database dump)
}

func (j Job) hostConfig() *container.HostConfig {
	hc := &container.HostConfig{Binds: j.Binds, Resources: container.Resources{
		Memory: int64(j.MemoryMB) * 1024 * 1024, NanoCPUs: int64(j.CPUs * 1e9), CPUShares: j.CPUShares,
	}, SecurityOpt: j.SecurityOpt}
	if j.MemoryMB > 0 {
		hc.MemorySwap = hc.Memory // no swap beyond the limit
	}
	for _, m := range j.Mounts {
		hc.Mounts = append(hc.Mounts, mount.Mount{Type: mount.TypeBind, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	if j.Pids > 0 {
		hc.PidsLimit = &j.Pids
	}
	if j.Network != "" {
		hc.NetworkMode = container.NetworkMode(j.Network)
	}
	return hc
}

// jobHost is j's host config with the log limits every container gets.
func (d *Docker) jobHost(ctx context.Context, j Job) *container.HostConfig {
	hc := j.hostConfig()
	hc.LogConfig = d.logConfig(ctx)
	if j.NoLog {
		hc.LogConfig = container.LogConfig{Type: "none"}
	}
	return hc
}

func (j Job) labels() map[string]string {
	l := map[string]string{LabelJob: "true"}
	for k, v := range j.Labels {
		l[k] = v
	}
	return l
}

// Execer runs commands inside existing containers and one-off job containers.
type Execer interface {
	Pull(ctx context.Context, image string) error
	Exec(ctx context.Context, containerName string, cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	RunJob(ctx context.Context, j Job, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	StartJob(ctx context.Context, name string, j Job) (string, error)
	Remove(ctx context.Context, id string) error
}

// StartJob creates and starts a named, detached job container (for example a
// throwaway database) and returns its id. The caller removes it.
func (d *Docker) StartJob(ctx context.Context, name string, j Job) (string, error) {
	if d.OnUse != nil {
		d.OnUse(j.Image)
	}
	cfg := &container.Config{Image: j.Image, Cmd: j.Cmd, Env: envList(j.Env), User: j.User, WorkingDir: j.Workdir,
		Labels: j.labels()}
	created, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: cfg, HostConfig: d.jobHost(ctx, j)})
	if err != nil {
		return "", fmt.Errorf("create job %s: %w", name, err)
	}
	if err := d.Start(ctx, created.ID); err != nil {
		_ = d.Remove(context.Background(), created.ID)
		return "", err
	}
	return created.ID, nil
}

// Exec runs cmd in a running container and returns its exit code.
func (d *Docker) Exec(ctx context.Context, containerName string, cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	opts := client.ExecCreateOptions{Cmd: cmd, AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true}
	created, err := d.cli.ExecCreate(ctx, containerName, opts)
	if cerrdefs.IsNotFound(err) {
		if id := d.component(ctx, containerName); id != "" {
			created, err = d.cli.ExecCreate(ctx, id, opts)
		}
	}
	if err != nil {
		return -1, fmt.Errorf("exec in %s: %w", containerName, err)
	}
	att, err := d.cli.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return -1, fmt.Errorf("exec attach: %w", err)
	}
	defer att.Close()
	// The connection is not tied to ctx: a command that hangs without a word would
	// be waited for for ever.
	defer context.AfterFunc(ctx, att.Close)()
	if err := pump(att.HijackedResponse, stdin, stdout, stderr); err != nil {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		return -1, err
	}
	for {
		res, err := d.cli.ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
		if err != nil {
			return -1, fmt.Errorf("exec inspect: %w", err)
		}
		if !res.Running {
			return res.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// component is the running container of a system component or a service, ""
// when there is none: their names change with their settings and releases.
func (d *Docker) component(ctx context.Context, service string) string {
	obs, err := d.List(ctx)
	if err != nil {
		return ""
	}
	found := ""
	for _, o := range obs {
		if !o.Running || o.Labels[LabelService] != service {
			continue
		}
		if o.Labels[LabelSystem] == "true" {
			return o.ID
		}
		if found == "" && o.Labels[LabelManaged] == "true" {
			found = o.ID // the newest: Docker lists it first
		}
	}
	return found
}

// RunJob runs j to completion, streaming stdin in and output out, and removes
// the container afterwards. When ctx ends the container is killed at once.
func (d *Docker) RunJob(ctx context.Context, j Job, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if d.OnUse != nil {
		d.OnUse(j.Image)
	}
	cfg := &container.Config{
		Image: j.Image, Cmd: j.Cmd, Env: envList(j.Env), User: j.User, WorkingDir: j.Workdir,
		Labels:       j.labels(),
		AttachStdout: true, AttachStderr: true,
	}
	if stdin != nil {
		cfg.OpenStdin, cfg.StdinOnce, cfg.AttachStdin = true, true, true
	}
	// Not cancelled with ctx: Docker can finish creating the container after a
	// cancelled call returned without its id, and nothing would remove it. A
	// ctx already done is handled below, by removing what was created.
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	created, err := d.cli.ContainerCreate(cctx, client.ContainerCreateOptions{Config: cfg, HostConfig: d.jobHost(cctx, j)})
	ccancel()
	if err != nil {
		return -1, fmt.Errorf("create job %s: %w", j.Image, err)
	}
	for _, n := range j.Networks {
		if _, err := d.cli.NetworkConnect(ctx, n, client.NetworkConnectOptions{Container: created.ID}); err != nil {
			d.removeJob(created.ID)
			return -1, fmt.Errorf("job %s: join network %s: %w", j.Image, n, err)
		}
	}
	// Reading the output blocks until the container exits: removing it is what
	// stops a cancelled or timed-out job. The container is gone when RunJob returns.
	done, killed := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(killed)
		select {
		case <-ctx.Done():
			_ = d.Remove(context.WithoutCancel(ctx), created.ID)
		case <-done:
		}
	}()
	defer func() {
		close(done)
		<-killed
		d.removeJob(created.ID)
	}()

	att, err := d.cli.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{
		Stream: true, Stdin: stdin != nil, Stdout: true, Stderr: true,
	})
	if err != nil {
		return -1, fmt.Errorf("attach job: %w", err)
	}
	defer att.Close()
	defer context.AfterFunc(ctx, att.Close)() // also when Docker does not remove the container
	wait := d.cli.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	if err := d.Start(ctx, created.ID); err != nil {
		return -1, err
	}
	if err := pump(att.HijackedResponse, stdin, stdout, stderr); err != nil {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		return -1, err
	}
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	select {
	case res := <-wait.Result:
		if res.Error != nil && res.Error.Message != "" {
			return int(res.StatusCode), errors.New(res.Error.Message)
		}
		return int(res.StatusCode), nil
	case err := <-wait.Error:
		return -1, fmt.Errorf("wait job: %w", err)
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

// removeJob removes a job's container for good. Docker can refuse a forced
// remove while it is still killing the container (a cancel racing its start);
// a refused remove left a stopped container behind, so it is retried.
func (d *Docker) removeJob(id string) {
	for try := 0; try < 20; try++ {
		if err := d.Remove(context.Background(), id); err == nil {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// pump copies stdin into a hijacked connection and demultiplexes its output.
func pump(h client.HijackedResponse, stdin io.Reader, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	inErr := make(chan error, 1)
	if stdin != nil {
		go func() {
			_, err := io.Copy(h.Conn, stdin)
			if cerr := h.CloseWrite(); err == nil {
				err = cerr
			}
			inErr <- err
		}()
	} else {
		inErr <- nil
	}
	if _, err := stdcopy.StdCopy(stdout, stderr, h.Reader); err != nil {
		return fmt.Errorf("read output: %w", err)
	}
	if err := <-inErr; err != nil {
		return fmt.Errorf("write input: %w", err)
	}
	return nil
}
