package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// LabelTestJob marks the container of a server job with the job's id.
const LabelTestJob = "art.zyphron.test-job"

// Job defaults (spec §7.5: 1 CPU, 2 GB, below live apps).
// jobPids caps a test job's processes: generous for parallel test runners,
// far below what would starve the host's apps.
const jobPids = 1024

const (
	jobWorkdir   = "/src"
	jobMemoryMB  = 2048
	jobCPUs      = 1
	jobTimeout   = 30 * time.Minute
	jobCPUShares = 256 // live containers have 1024
	maxLogPost   = 512 << 10
	maxLogBuffer = 8 << 20
)

var jobIDRe = regexp.MustCompile(`^[a-z0-9]{1,40}$`)

// jobWorker claims jobs from the server and runs them one at a time.
type jobWorker struct {
	RT         runtime.Runtime   // pulls images, sweeps leftovers
	Jobs       release.JobRunner // runs the container
	Client     func() (Client, bool)
	Dir        string // scratch space for checkout copies
	SourceRoot string // checkouts must be under it; empty allows none
	LongPoll   time.Duration
	Heartbeat  time.Duration // how often output (or a heartbeat) goes to the server
	RetryMin   time.Duration
	RetryMax   time.Duration
	Log        *slog.Logger
}

// Loop runs jobs until ctx ends.
func (w *jobWorker) Loop(ctx context.Context) {
	if w.Log == nil {
		w.Log = slog.New(slog.DiscardHandler)
	}
	w.sweep(ctx)
	backoff := w.RetryMin
	for ctx.Err() == nil {
		c, ok := w.Client()
		if !ok {
			sleep(ctx, w.RetryMax)
			continue
		}
		j, ok, err := c.ClaimJob(ctx, w.LongPoll)
		if err != nil {
			if ctx.Err() == nil {
				w.Log.Debug("no job claimed", "err", err, "retry_in", backoff)
			}
			sleep(ctx, backoff)
			backoff = min(backoff*2, w.RetryMax)
			continue
		}
		backoff = w.RetryMin
		if !ok {
			continue
		}
		w.Log.Info("job claimed", "job", j.ID, "image", j.Image)
		res := w.run(ctx, c, j)
		w.Log.Info("job finished", "job", j.ID, "exit_code", res.ExitCode, "error", res.Error)
		w.report(ctx, c, j.ID, res)
	}
}

// sweep removes job containers and copies left by an agent that stopped mid-job.
func (w *jobWorker) sweep(ctx context.Context) {
	if obs, err := w.RT.List(ctx); err == nil {
		for _, o := range obs {
			if o.Labels[LabelTestJob] != "" {
				_ = w.RT.Remove(ctx, o.ID)
			}
		}
	}
	if entries, err := os.ReadDir(w.Dir); err == nil {
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(w.Dir, e.Name()))
		}
	}
}

func (w *jobWorker) run(ctx context.Context, c Client, j plan.Job) plan.JobResult {
	if !jobIDRe.MatchString(j.ID) {
		return plan.JobResult{ExitCode: -1, Error: fmt.Sprintf("job id %q is not valid", j.ID)}
	}
	if err := j.Validate(); err != nil {
		return plan.JobResult{ExitCode: -1, Error: err.Error()}
	}
	timeout := jobTimeout
	if j.TimeoutSec > 0 {
		timeout = time.Duration(j.TimeoutSec) * time.Second
	}
	jctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	var cancelled atomic.Bool
	logs := &logShipper{post: func(ctx context.Context, b []byte) (bool, error) { return c.JobLog(ctx, j.ID, b) }}
	shipped := make(chan struct{})
	go func() {
		defer close(shipped)
		logs.loop(jctx, w.Heartbeat, func() { cancelled.Store(true); stop() })
	}()
	finish := func(res plan.JobResult) plan.JobResult {
		stop()
		<-shipped
		switch {
		case res.Error == "":
		case cancelled.Load():
			res = plan.JobResult{ExitCode: -1, Error: "cancelled"}
		}
		if res.Error != "" {
			_, _ = fmt.Fprintf(logs, "=> %s\n", res.Error)
		}
		logs.drain(ctx)
		return res
	}

	rj := runtime.Job{Image: j.Image, Cmd: j.Cmd, Env: j.Env, Workdir: j.Workdir, MemoryMB: j.MemoryMB, CPUs: j.CPUs,
		CPUShares: jobCPUShares, Pids: jobPids, Labels: map[string]string{LabelTestJob: j.ID}, SecurityOpt: []string{"no-new-privileges:true"}}
	if rj.Workdir == "" {
		rj.Workdir = jobWorkdir
	}
	if rj.MemoryMB == 0 {
		rj.MemoryMB = jobMemoryMB
	}
	if rj.CPUs == 0 {
		rj.CPUs = jobCPUs
	}
	if j.SourceDir != "" {
		if err := within(w.SourceRoot, j.SourceDir); err != nil {
			return finish(plan.JobResult{ExitCode: -1, Error: err.Error()})
		}
		scratch := filepath.Join(w.Dir, j.ID)
		defer func() { _ = os.RemoveAll(scratch) }()
		cp := filepath.Join(scratch, "src")
		if err := os.MkdirAll(scratch, 0o700); err != nil {
			return finish(plan.JobResult{ExitCode: -1, Error: err.Error()})
		}
		if err := os.CopyFS(cp, os.DirFS(j.SourceDir)); err != nil {
			return finish(plan.JobResult{ExitCode: -1, Error: "copy the checkout: " + err.Error()})
		}
		rj.Binds = []string{cp + ":" + rj.Workdir}
	}
	if have, err := w.RT.HasImage(jctx, j.Image); err != nil || !have {
		_, _ = fmt.Fprintf(logs, "=> pulling %s\n", j.Image)
		if err := w.RT.Pull(jctx, j.Image); err != nil {
			return finish(plan.JobResult{ExitCode: -1, Error: w.why(ctx, jctx, timeout, err)})
		}
	}
	_, _ = fmt.Fprintf(logs, "=> %s\n", strings.Join(j.Cmd, " "))
	code, err := w.Jobs.RunJob(jctx, rj, nil, logs, logs)
	if err != nil || jctx.Err() != nil {
		return finish(plan.JobResult{ExitCode: -1, Error: w.why(ctx, jctx, timeout, err)})
	}
	return finish(plan.JobResult{ExitCode: code})
}

// why names the reason a job did not run to completion.
func (w *jobWorker) why(ctx, jctx context.Context, timeout time.Duration, err error) string {
	switch {
	case ctx.Err() != nil:
		return "the agent stopped during the job"
	case errors.Is(jctx.Err(), context.DeadlineExceeded):
		return fmt.Sprintf("timed out after %s", timeout)
	case jctx.Err() != nil:
		return "cancelled"
	case err != nil:
		return err.Error()
	}
	return "unknown error"
}

// report sends the result, retrying for a while if the server is unreachable.
func (w *jobWorker) report(ctx context.Context, c Client, id string, res plan.JobResult) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	backoff := w.RetryMin
	for {
		err := c.JobResult(rctx, id, res)
		if err == nil || errors.Is(err, plan.ErrNoJob) {
			return
		}
		if rctx.Err() != nil {
			w.Log.Error("job result not delivered", "job", id, "err", err)
			return
		}
		sleep(rctx, backoff)
		backoff = min(backoff*2, w.RetryMax)
	}
}

// within checks that dir is root or below it, after resolving symlinks.
func within(root, dir string) error {
	if root == "" {
		return errors.New("this agent has no source root: jobs with a checkout are refused")
	}
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("source root: %w", err)
	}
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("source_dir: %w", err)
	}
	rel, err := filepath.Rel(r, d)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("source_dir %s is outside %s", dir, root)
	}
	return nil
}

// logShipper buffers job output and posts it to the server.
type logShipper struct {
	mu      sync.Mutex
	buf     []byte
	dropped bool
	post    func(ctx context.Context, b []byte) (cancelled bool, err error)
}

func (s *logShipper) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf)+len(p) > maxLogBuffer {
		// The server has been unreachable for a long time: keep the newest output.
		if !s.dropped {
			s.dropped = true
		}
		over := len(s.buf) + len(p) - maxLogBuffer
		if over >= len(s.buf) {
			s.buf = s.buf[:0]
		} else {
			s.buf = s.buf[over:]
		}
	}
	s.buf = append(s.buf, p...)
	return len(p), nil
}

// take removes up to maxLogPost bytes from the buffer.
func (s *logShipper) take() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := min(len(s.buf), maxLogPost)
	out := append([]byte(nil), s.buf[:n]...)
	if s.dropped {
		out = append([]byte("[... earlier output dropped: the server was unreachable ...]\n"), out...)
		s.dropped = false
	}
	s.buf = s.buf[n:]
	return out
}

func (s *logShipper) putBack(b []byte) {
	s.mu.Lock()
	s.buf = append(b, s.buf...)
	s.mu.Unlock()
}

func (s *logShipper) pending() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.buf) > 0 }

// loop posts output (an empty post is a heartbeat) every interval until ctx
// ends, and calls stop when the server says the job was cancelled or is gone.
func (s *logShipper) loop(ctx context.Context, interval time.Duration, stop func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		b := s.take()
		cancelled, err := s.post(ctx, b)
		switch {
		case cancelled || errors.Is(err, plan.ErrNoJob):
			stop()
			return
		case err != nil:
			s.putBack(b)
		}
	}
}

// drain sends what is left after the job ends.
func (s *logShipper) drain(ctx context.Context) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for s.pending() && dctx.Err() == nil {
		b := s.take()
		if _, err := s.post(dctx, b); err != nil {
			if errors.Is(err, plan.ErrNoJob) {
				return
			}
			s.putBack(b)
			sleep(dctx, time.Second)
		}
	}
}

var _ io.Writer = (*logShipper)(nil)
