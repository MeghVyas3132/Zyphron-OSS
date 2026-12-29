// Package pipeline runs a service's CI/CD: checkout, test, build, release
// (spec §7.5). The server runs one Runner; tests run as agent jobs.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/build"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// Steps of a run, in order.
const (
	StepCheckout = "checkout"
	StepTest     = "test"
	StepBuild    = "build"
	StepRelease  = "release"
)

// Steps lists the steps in the order they run.
var Steps = []string{StepCheckout, StepTest, StepBuild, StepRelease}

// Statuses of runs and steps.
const (
	StatusQueued      = "queued"
	StatusRunning     = "running"
	StatusPassed      = "passed"
	StatusFailed      = "failed"
	StatusSkipped     = "skipped"
	StatusCancelled   = "cancelled"
	StatusInterrupted = "interrupted" // the server stopped during the run
)

// Request asks for a run of one service at a ref.
type Request struct {
	Project string `json:"project"`
	Service string `json:"service"`
	Trigger string `json:"trigger"`          // push, pr, manual
	Ref     string `json:"ref"`              // what to check out
	Branch  string `json:"branch,omitempty"` // a newer run on the same branch cancels this one
	PR      int    `json:"pr,omitempty"`
	Repo    string `json:"repo,omitempty"` // where the source comes from (the Source decides)
	// Installation is the GitHub App installation that can read Repo.
	Installation int64 `json:"installation,omitempty"`
	// Before is the commit a push replaced on Branch; Forced marks a force push.
	Before string `json:"before,omitempty"`
	Forced bool   `json:"forced,omitempty"`
}

// ErrSuperseded is a push whose commit a newer push already replaced (its
// webhook arrived late): it starts nothing.
var ErrSuperseded = errors.New("a newer push already replaced this commit")

// Run is a pipeline run as stored.
type Run struct {
	Request
	ID     string `json:"id"`
	SHA    string `json:"sha,omitempty"`
	Status string `json:"status"`
}

// Store keeps runs, their steps and logs.
type Store interface {
	CreateRun(ctx context.Context, r Run) (string, error) // status queued, every step queued
	SetRun(ctx context.Context, id, status string) error
	SetSHA(ctx context.Context, id, sha string) error
	SetStep(ctx context.Context, id, step, status string) error
	AppendLog(ctx context.Context, id, step string, b []byte) error
	RequireTests(ctx context.Context, project, service string) (bool, error)
	// Superseded reports whether a run on branch was a push that replaced ref.
	Superseded(ctx context.Context, project, service, branch, ref string) (bool, error)
}

// Source checks out a request's code into dir and returns the commit.
type Source interface {
	Fetch(ctx context.Context, req Request, dir string) (sha string, err error)
}

// Jobs runs a job on the agent and returns how it ended, streaming its output.
type Jobs interface {
	Run(ctx context.Context, j plan.Job, logs io.Writer) (plan.JobResult, error)
}

// Builder builds and pushes images (build.Builder satisfies it).
type Builder interface {
	CheckArch(ctx context.Context, spec build.Spec) error
	Build(ctx context.Context, spec build.Spec, srcDir, image string, logs io.Writer) (string, error)
}

// Releaser starts a release of an image (db.DB satisfies it).
type Releaser interface {
	CreateRelease(ctx context.Context, project, service, image, strategy string) (string, error)
}

// Runner runs pipelines, each in its own goroutine.
type Runner struct {
	// SetDetected records what a production build detected, before its release:
	// the framework ("" for a Dockerfile), which limits default by, and the port
	// (0: unknown). Optional.
	SetDetected func(ctx context.Context, project, service, stack string, port int) error
	Store       Store
	Source      Source
	Jobs        Jobs
	Builder     Builder
	Releaser    Releaser
	// SourceRoot holds checkouts while a run lasts; the agent's --job-sources.
	SourceRoot string
	// PushRepo is the registry as BuildKit reaches it, PullRepo as the agent does.
	PushRepo, PullRepo string
	// Preview deploys a pull request's image to its preview and returns the
	// preview's URL and the release it started. Nil: pull request runs stop
	// after the build. env is zyphron.yaml's preview settings.
	Preview func(ctx context.Context, req Request, image string, env map[string]string) (url, release string, err error)
	// Observer, if set, hears about the run's progress (status on GitHub).
	Observer Observer
	// Concurrency is how many runs go at once (0: one). The rest wait queued:
	// builds share one BuildKit daemon and tests the agent's job slot.
	Concurrency int

	mu      sync.Mutex
	running map[string]*active
	slots   chan struct{}
}

// Observer hears about runs as they go. Its methods must return quickly:
// reporting never holds up or fails a run.
type Observer interface {
	StepChanged(r Run, step, status string)
	Released(r Run, release string)
	Previewed(r Run, release, url string)
}

type active struct {
	req    Request
	cancel context.CancelFunc
	done   chan struct{}
}

// Start records a run and begins it. A run still going on the same project,
// service and branch is cancelled: the newer commit wins. A push whose commit
// a recorded push already replaced is refused with ErrSuperseded.
func (r *Runner) Start(ctx context.Context, req Request) (string, error) {
	if req.Branch != "" && req.Ref != "" && !req.Forced {
		stale, err := r.Store.Superseded(ctx, req.Project, req.Service, req.Branch, req.Ref)
		if err != nil {
			return "", err
		}
		if stale {
			return "", ErrSuperseded
		}
	}
	id, err := r.Store.CreateRun(ctx, Run{Request: req})
	if err != nil {
		return "", err
	}
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a := &active{req: req, cancel: cancel, done: make(chan struct{})}
	r.mu.Lock()
	if r.running == nil {
		r.running = map[string]*active{}
		r.slots = make(chan struct{}, max(r.Concurrency, 1))
	}
	for _, o := range r.running {
		if req.Branch != "" && o.req.Project == req.Project && o.req.Service == req.Service && o.req.Branch == req.Branch {
			o.cancel()
		}
	}
	r.running[id] = a
	r.mu.Unlock()
	go func() {
		defer close(a.done)
		defer cancel()
		r.run(rctx, id, req)
		r.mu.Lock()
		delete(r.running, id)
		r.mu.Unlock()
	}()
	return id, nil
}

// Cancel stops run id; false if it is not running here.
func (r *Runner) Cancel(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.running[id]
	if ok {
		a.cancel()
	}
	return ok
}

// CancelPR stops the runs (queued or going) of pull request pr on a
// project's service, which was closed, and returns how many there were.
func (r *Runner) CancelPR(project, service string, pr int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, a := range r.running {
		if pr > 0 && a.req.PR == pr && a.req.Project == project && a.req.Service == service {
			a.cancel()
			n++
		}
	}
	return n
}

// Wait returns when run id has ended (at once if it is not running).
func (r *Runner) Wait(id string) {
	r.mu.Lock()
	a, ok := r.running[id]
	r.mu.Unlock()
	if ok {
		<-a.done
	}
}

// stepLog writes a step's output to the store.
type stepLog struct {
	ctx   context.Context
	store Store
	id    string
	step  string
}

func (l stepLog) Write(p []byte) (int, error) {
	if err := l.store.AppendLog(l.ctx, l.id, l.step, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// settle stores how something ended. It tries until that worked: a database
// that restarts at the wrong moment would leave a run "running" until the
// server restarts, and Zyphron waits for running builds before it updates.
func settle(store func() error) {
	for wait := 250 * time.Millisecond; ; wait = min(2*wait, 30*time.Second) {
		if err := store(); err == nil || errors.Is(err, db.ErrNotFound) || errors.Is(err, db.ErrNoJob) {
			return
		}
		time.Sleep(wait)
	}
}

// run executes the steps and returns the run's final status.
func (r *Runner) run(ctx context.Context, id string, req Request) string {
	// Bookkeeping outlives cancellation: a cancelled run still records why.
	bk := context.WithoutCancel(ctx)
	logTo := func(step string) io.Writer { return stepLog{ctx: bk, store: r.Store, id: id, step: step} }
	cur := Run{Request: req, ID: id, Status: StatusRunning}
	set := func(step, status string) {
		store := func() error { return r.Store.SetStep(bk, id, step, status) }
		if status == StatusRunning {
			_ = store()
		} else {
			settle(store)
		}
		if r.Observer != nil {
			r.Observer.StepChanged(cur, step, status)
		}
	}
	finish := func(status string) string {
		settle(func() error { return r.Store.SetRun(bk, id, status) })
		return status
	}
	// Wait for a slot; a run superseded or cancelled meanwhile runs nothing.
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		set(StepCheckout, StatusCancelled)
		for _, s := range Steps[1:] {
			set(s, StatusSkipped)
		}
		return finish(StatusCancelled)
	}
	_ = r.Store.SetRun(bk, id, StatusRunning)

	next := 0
	end := func(step, status string, err error) string {
		if err != nil {
			_, _ = fmt.Fprintf(logTo(step), "=> %s\n", err)
		}
		set(step, status)
		for _, s := range Steps[next+1:] {
			set(s, StatusSkipped)
		}
		return finish(status)
	}
	// failed names a step's outcome: cancelled if ctx ended, else failed.
	failed := func(step string, err error) string {
		if ctx.Err() != nil {
			return end(step, StatusCancelled, errors.New("cancelled"))
		}
		return end(step, StatusFailed, err)
	}

	// checkout
	set(StepCheckout, StatusRunning)
	dir := filepath.Join(r.SourceRoot, id)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the agent copies it as root; nothing secret
		return failed(StepCheckout, err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sha, err := r.Source.Fetch(ctx, req, dir)
	if err != nil {
		return failed(StepCheckout, fmt.Errorf("checkout %s: %w", req.Ref, err))
	}
	_ = r.Store.SetSHA(bk, id, sha)
	cur.SHA = sha
	_, _ = fmt.Fprintf(logTo(StepCheckout), "=> checked out %s at %s\n", req.Ref, sha)
	spec, err := build.Detect(dir, req.Service)
	if err != nil {
		return failed(StepCheckout, err)
	}
	for _, w := range spec.Warnings {
		_, _ = fmt.Fprintf(logTo(StepCheckout), "warning: %s\n", w)
	}
	set(StepCheckout, StatusPassed)

	// test
	next = 1
	if len(spec.Tests) == 0 {
		required, err := r.Store.RequireTests(bk, req.Project, req.Service)
		if err != nil {
			return failed(StepTest, err)
		}
		if required {
			return failed(StepTest, errors.New("no tests found, and this service requires passing tests"))
		}
		_, _ = io.WriteString(logTo(StepTest), "warning: no tests found; deploying without them\n")
		set(StepTest, StatusSkipped)
	} else {
		set(StepTest, StatusRunning)
		for _, cmd := range spec.Tests {
			res, err := r.Jobs.Run(ctx, plan.Job{Image: spec.TestImage, Cmd: cmd, SourceDir: dir, Workdir: "/src",
				Env: map[string]string{"CI": "true"}}, logTo(StepTest))
			if err == nil && res.Error != "" {
				err = errors.New(res.Error)
			}
			if err == nil && res.ExitCode != 0 {
				err = fmt.Errorf("%s exited with %d", strings.Join(cmd, " "), res.ExitCode)
			}
			if err != nil || ctx.Err() != nil {
				return failed(StepTest, err)
			}
		}
		set(StepTest, StatusPassed)
	}

	// build
	next = 2
	set(StepBuild, StatusRunning)
	if err := r.Builder.CheckArch(ctx, spec); err != nil {
		return failed(StepBuild, err)
	}
	repo := req.Project + "/" + req.Service
	if req.PR != 0 {
		// A pull request's images have their own repository: production's
		// retention never touches them, and closing the pull request frees them.
		repo = req.Project + "/" + compile.PreviewName(req.Service, req.PR)
	}
	digest, err := r.Builder.Build(ctx, spec, dir, r.PushRepo+"/"+repo+":"+id, logTo(StepBuild))
	if err != nil || ctx.Err() != nil {
		return failed(StepBuild, err)
	}
	set(StepBuild, StatusPassed)

	// release: never once the run is cancelled.
	next = 3
	if ctx.Err() != nil {
		return failed(StepRelease, nil)
	}
	image := r.PullRepo + "/" + repo + "@" + digest
	if req.PR != 0 {
		// A pull request never releases to production: it goes to its preview.
		if r.Preview == nil || !spec.Preview.On() {
			why := "previews are not set up"
			if !spec.Preview.On() {
				why = "previews are off in zyphron.yaml"
			}
			_, _ = fmt.Fprintf(logTo(StepRelease), "=> pull request: built and tested; %s, nothing deployed\n", why)
			set(StepRelease, StatusSkipped)
			return finish(StatusPassed)
		}
		set(StepRelease, StatusRunning)
		url, rel, err := r.Preview(ctx, req, image, spec.Preview.Env)
		if err != nil {
			return failed(StepRelease, fmt.Errorf("preview: %w", err))
		}
		_, _ = fmt.Fprintf(logTo(StepRelease), "=> preview at %s\n", url)
		if r.Observer != nil {
			r.Observer.Previewed(cur, rel, url)
		}
		set(StepRelease, StatusPassed)
		return finish(StatusPassed)
	}
	set(StepRelease, StatusRunning)
	if r.SetDetected != nil {
		if err := r.SetDetected(ctx, req.Project, req.Service, spec.Framework, spec.Port); err != nil {
			return failed(StepRelease, fmt.Errorf("record what the build found: %w", err))
		}
	}
	rel, err := r.Releaser.CreateRelease(ctx, req.Project, req.Service, image, "")
	if err != nil {
		return failed(StepRelease, err)
	}
	_, _ = fmt.Fprintf(logTo(StepRelease), "=> release %s started\n", rel)
	if r.Observer != nil {
		r.Observer.Released(cur, rel)
	}
	set(StepRelease, StatusPassed)
	return finish(StatusPassed)
}
