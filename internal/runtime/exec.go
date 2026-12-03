package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// LabelJob marks short-lived job containers. The reconciler ignores them.
const LabelJob = "art.zyphron.job"

// Job is a container run once to completion, such as a backup.
type Job struct {
	Image   string
	Cmd     []string
	Env     map[string]string
	Binds   []string // "host:container[:ro]"
	User    string   // "uid:gid"; empty means the image default
	Network string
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
	cfg := &container.Config{Image: j.Image, Cmd: j.Cmd, Env: envList(j.Env), User: j.User,
		Labels: map[string]string{LabelJob: "true"}}
	hc := &container.HostConfig{Binds: j.Binds}
	if j.Network != "" {
		hc.NetworkMode = container.NetworkMode(j.Network)
	}
	created, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: cfg, HostConfig: hc})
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
	created, err := d.cli.ExecCreate(ctx, containerName, client.ExecCreateOptions{
		Cmd: cmd, AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return -1, fmt.Errorf("exec in %s: %w", containerName, err)
	}
	att, err := d.cli.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return -1, fmt.Errorf("exec attach: %w", err)
	}
	defer att.Close()
	if err := pump(att.HijackedResponse, stdin, stdout, stderr); err != nil {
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

// RunJob runs j to completion, streaming stdin in and output out, and removes
// the container afterwards.
func (d *Docker) RunJob(ctx context.Context, j Job, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cfg := &container.Config{
		Image: j.Image, Cmd: j.Cmd, Env: envList(j.Env), User: j.User,
		Labels:       map[string]string{LabelJob: "true"},
		AttachStdout: true, AttachStderr: true,
	}
	if stdin != nil {
		cfg.OpenStdin, cfg.StdinOnce, cfg.AttachStdin = true, true, true
	}
	hc := &container.HostConfig{Binds: j.Binds}
	if j.Network != "" {
		hc.NetworkMode = container.NetworkMode(j.Network)
	}
	created, err := d.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hc})
	if err != nil {
		return -1, fmt.Errorf("create job %s: %w", j.Image, err)
	}
	defer func() { _ = d.Remove(context.Background(), created.ID) }()

	att, err := d.cli.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{
		Stream: true, Stdin: stdin != nil, Stdout: true, Stderr: true,
	})
	if err != nil {
		return -1, fmt.Errorf("attach job: %w", err)
	}
	defer att.Close()
	wait := d.cli.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	if err := d.Start(ctx, created.ID); err != nil {
		return -1, err
	}
	if err := pump(att.HijackedResponse, stdin, stdout, stderr); err != nil {
		return -1, err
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
