package github

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// KindReportFailed is the feed event for a status GitHub never received.
const KindReportFailed = "github.report_failed"

// previewMarker identifies the app's preview comment on a pull request.
const previewMarker = "<!-- zyphron-preview -->"

// LogSource reads a run's output (the database).
type LogSource interface {
	RunLogs(ctx context.Context, id string, after int64) ([]db.RunLogChunk, error)
}

// DeploymentStore remembers which GitHub Deployment a release is, so its
// status can follow the release after a server restart.
type DeploymentStore interface {
	PutDeployment(ctx context.Context, release, repo string, installation, id int64) error
	Deployment(ctx context.Context, release string) (repo string, installation, id int64, err error)
}

// Feed records events in the activity feed.
type Feed interface {
	RecordEvents(ctx context.Context, evs []release.Event) ([]release.Event, error)
}

// Reporter shows runs and releases on GitHub: a Check Run each for the test
// and build steps, a Deployment per release whose status follows it, and
// one preview comment per pull request. Reports go through one queue in
// order, are retried, and a report that still fails is recorded in the
// feed; nothing here holds up or fails a run.
type Reporter struct {
	Apps        AppProvider
	Logs        LogSource
	Deployments DeploymentStore
	Feed        Feed
	Attempts    int           // default 5
	Backoff     time.Duration // first retry delay, doubling; default 2 s
	Log         *slog.Logger

	mu       sync.Mutex
	queue    chan task
	done     chan struct{}
	stopping chan struct{}      // closed by Close: no more retries
	abort    context.CancelFunc // cancels reports still running when Close gives up
	ctx      context.Context
	closed   bool
	checks   map[string]int64 // run id + check name → check run id (worker only)
}

type task struct {
	what    string // for the feed: "the test check", ...
	service string // project-service
	do      func(ctx context.Context) error
}

const queueSize = 1000

var checkNames = map[string]string{pipeline.StepTest: "zyphron/test", pipeline.StepBuild: "zyphron/build"}

func (r *Reporter) log() *slog.Logger {
	if r.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return r.Log
}

func (r *Reporter) enqueue(t task) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if r.queue == nil {
		r.queue, r.done, r.stopping, r.checks = make(chan task, queueSize), make(chan struct{}), make(chan struct{}), map[string]int64{}
		r.ctx, r.abort = context.WithCancel(context.Background())
		go r.work()
	}
	select {
	case r.queue <- t:
	default:
		r.log().Error("github status queue full: report dropped", "what", t.what)
	}
}

// closeWait bounds how long Close waits for the queue: a GitHub outage must
// not hold up the server's shutdown.
const closeWait = 30 * time.Second

// Close stops retrying, gives what is queued one more try, and stops; it
// waits at most closeWait.
func (r *Reporter) Close() {
	r.mu.Lock()
	if r.closed || r.queue == nil {
		r.closed = true
		r.mu.Unlock()
		return
	}
	r.closed = true
	close(r.stopping)
	close(r.queue)
	r.mu.Unlock()
	select {
	case <-r.done:
	case <-time.After(closeWait):
		r.abort()
		r.log().Error("github status: shutting down with reports unsent")
	}
}

func (r *Reporter) work() {
	defer close(r.done)
	for t := range r.queue {
		r.attempt(t)
	}
}

func retryable(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Status >= 500 || apiErr.Status == http.StatusTooManyRequests
	}
	return !errors.Is(err, ErrNotSetUp)
}

func (r *Reporter) attempt(t task) {
	attempts, wait := r.Attempts, r.Backoff
	if attempts <= 0 {
		attempts = 5
	}
	if wait <= 0 {
		wait = 2 * time.Second
	}
	var err error
	for i := 0; i < attempts; i++ {
		timeout := time.Minute
		if r.isStopping() {
			timeout = 10 * time.Second
		}
		ctx, cancel := context.WithTimeout(r.ctx, timeout)
		err = t.do(ctx)
		cancel()
		if err == nil || !retryable(err) || i == attempts-1 {
			break
		}
		select {
		case <-time.After(wait):
			wait *= 2
			continue
		case <-r.stopping: // shutting down: no more retries
		}
		break
	}
	if err == nil || errors.Is(err, ErrNotSetUp) {
		return
	}
	r.log().Error("github status", "what", t.what, "err", err)
	if r.Feed == nil {
		return
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	ev := release.Event{ID: "github-" + hex.EncodeToString(b), Service: t.service, Kind: KindReportFailed,
		Message: fmt.Sprintf("could not report %s to GitHub: %v", t.what, err), At: time.Now().UTC()}
	if _, ferr := r.Feed.RecordEvents(context.Background(), []release.Event{ev}); ferr != nil {
		r.log().Error("feed", "err", ferr)
	}
}

func (r *Reporter) isStopping() bool {
	select {
	case <-r.stopping:
		return true
	default:
		return false
	}
}

// onGitHub reports whether a run's source is a GitHub repository.
func onGitHub(run pipeline.Run) bool { return ValidRepo(run.Repo) && !filepath.IsAbs(run.Repo) }

// token returns an installation token for run's repository.
func (r *Reporter) token(ctx context.Context, repo string, inst int64) (*App, string, error) {
	app, err := r.Apps.App(ctx)
	if err != nil {
		return nil, "", err
	}
	if inst == 0 {
		if inst, err = app.Installation(ctx, repo); err != nil {
			return nil, "", err
		}
	}
	tok, err := app.InstallationToken(ctx, inst)
	return app, tok, err
}

// StepChanged opens or completes the step's Check Run (pipeline.Observer).
func (r *Reporter) StepChanged(run pipeline.Run, step, status string) {
	name, ok := checkNames[step]
	if !ok || !onGitHub(run) || run.SHA == "" || status == pipeline.StatusQueued {
		return
	}
	r.enqueue(task{what: "the " + name + " check", service: run.Project + "-" + run.Service, do: func(ctx context.Context) error {
		app, tok, err := r.token(ctx, run.Repo, run.Installation)
		if err != nil {
			return err
		}
		key := run.ID + " " + name
		path := "/repos/" + run.Repo + "/check-runs"
		if status == pipeline.StatusRunning {
			var out struct {
				ID int64 `json:"id"`
			}
			err := app.do(ctx, http.MethodPost, path, "token "+tok, map[string]any{"name": name, "head_sha": run.SHA,
				"status": "in_progress", "external_id": run.ID, "started_at": time.Now().UTC().Format(time.RFC3339)}, &out)
			if err == nil {
				r.checks[key] = out.ID
			}
			return err
		}
		body := map[string]any{"status": "completed", "conclusion": conclusion(status),
			"completed_at": time.Now().UTC().Format(time.RFC3339), "output": r.output(ctx, run, step, status)}
		if id, ok := r.checks[key]; ok {
			err := app.do(ctx, http.MethodPatch, fmt.Sprintf("%s/%d", path, id), "token "+tok, body, nil)
			if err == nil {
				delete(r.checks, key)
			}
			return err
		}
		body["name"], body["head_sha"], body["external_id"] = name, run.SHA, run.ID
		return app.do(ctx, http.MethodPost, path, "token "+tok, body, nil)
	}})
}

func conclusion(status string) string {
	switch status {
	case pipeline.StatusPassed:
		return "success"
	case pipeline.StatusFailed:
		return "failure"
	case pipeline.StatusSkipped:
		return "skipped"
	case pipeline.StatusInterrupted:
		return "failure"
	default: // cancelled
		return "cancelled"
	}
}

// output is the check's title and summary: for a failure, the step's last
// 50 lines of output.
func (r *Reporter) output(ctx context.Context, run pipeline.Run, step, status string) map[string]string {
	title := fmt.Sprintf("%s %s", strings.ToUpper(step[:1])+step[1:], status)
	summary := fmt.Sprintf("Run `%s` of %s/%s. Full output: `zyphron logs %s`", run.ID, run.Project, run.Service, run.ID)
	if status == pipeline.StatusInterrupted {
		summary = "The Zyphron server restarted during this step, so the run stopped. Push again, or run `zyphron run " +
			run.Project + "/" + run.Service + " --ref " + run.SHA + "`.\n\n" + summary
	}
	if status == pipeline.StatusFailed && r.Logs != nil {
		if tail := r.tail(ctx, run.ID, step, 50); tail != "" {
			summary = fmt.Sprintf("The %s step failed. Last lines of its output:\n\n```\n%s\n```\n\n%s", step, tail, summary)
		}
	}
	return map[string]string{"title": title, "summary": summary}
}

// tailBytes is more than a check's summary holds of a step's last lines.
const tailBytes = 64 << 10

// tail is the last n lines a step wrote. It keeps no more than tailBytes of the
// step in memory: a test may have written a gigabyte before it failed.
func (r *Reporter) tail(ctx context.Context, id, step string, n int) string {
	var buf []byte
	var after int64
	for {
		chunks, err := r.Logs.RunLogs(ctx, id, after)
		if err != nil || len(chunks) == 0 {
			break
		}
		for _, c := range chunks {
			if c.Step == step {
				buf = append(buf, c.Data...)
				if extra := len(buf) - tailBytes; extra > 0 {
					buf = append(buf[:0], buf[extra:]...)
				}
			}
			after = c.Seq
		}
	}
	lines := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		if len(l) > 500 {
			lines[i] = l[:500] + "..."
		}
	}
	return strings.Join(lines, "\n")
}

// deploy creates a Deployment of run's commit and gives it its first status.
func (r *Reporter) deploy(ctx context.Context, run pipeline.Run, env string, production bool, state, url string) (int64, error) {
	app, tok, err := r.token(ctx, run.Repo, run.Installation)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := app.do(ctx, http.MethodPost, "/repos/"+run.Repo+"/deployments", "token "+tok, map[string]any{
		"ref": run.SHA, "environment": env, "auto_merge": false, "required_contexts": []string{},
		"production_environment": production, "transient_environment": !production,
		"description": "Zyphron run " + run.ID}, &out); err != nil {
		return 0, err
	}
	status := map[string]any{"state": state, "description": "Zyphron run " + run.ID}
	if url != "" {
		status["environment_url"] = url
	}
	return out.ID, app.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/deployments/%d/statuses", run.Repo, out.ID), "token "+tok, status, nil)
}

// Released opens a production Deployment for the release (pipeline.Observer).
func (r *Reporter) Released(run pipeline.Run, rel string) {
	if !onGitHub(run) {
		return
	}
	r.enqueue(task{what: "release " + rel, service: run.Project + "-" + run.Service, do: func(ctx context.Context) error {
		if _, _, id, err := r.Deployments.Deployment(ctx, rel); err == nil && id != 0 {
			return nil // created by an earlier attempt
		}
		id, err := r.deploy(ctx, run, "production", true, "in_progress", "")
		if id != 0 {
			if perr := r.Deployments.PutDeployment(ctx, rel, run.Repo, run.Installation, id); perr != nil {
				return perr
			}
		}
		return err
	}})
}

var outcomes = map[string]string{release.KindPromoted: "success", release.KindRolledBack: "failure", release.KindFailed: "failure"}

// Notify moves a release's Deployment to its outcome (api.Notifier).
func (r *Reporter) Notify(evs []release.Event) {
	for _, e := range evs {
		state, ok := outcomes[e.Kind]
		if !ok || e.Release == "" {
			continue
		}
		r.enqueue(task{what: "the outcome of release " + e.Release, service: e.Service, do: func(ctx context.Context) error {
			repo, inst, id, err := r.Deployments.Deployment(ctx, e.Release)
			if errors.Is(err, db.ErrNotFound) {
				return nil // not deployed from GitHub
			}
			if err != nil {
				return err
			}
			app, tok, err := r.token(ctx, repo, inst)
			if err != nil {
				return err
			}
			desc := e.Message
			if len(desc) > 140 { // GitHub's limit
				desc = desc[:137] + "..."
			}
			return app.do(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/deployments/%d/statuses", repo, id), "token "+tok,
				map[string]any{"state": state, "description": desc}, nil)
		}})
	}
}

// Previewed records the pull request's preview release as a Deployment in
// progress (Notify moves it to its outcome, as for production) and keeps one
// comment on the pull request pointing at it (pipeline.Observer).
func (r *Reporter) Previewed(run pipeline.Run, rel, url string) {
	if !onGitHub(run) || run.PR == 0 {
		return
	}
	r.enqueue(task{what: fmt.Sprintf("the preview of pull request #%d", run.PR), service: run.Project + "-" + run.Service,
		do: func(ctx context.Context) error {
			if _, _, id, err := r.Deployments.Deployment(ctx, rel); err != nil || id == 0 {
				id, err := r.deploy(ctx, run, fmt.Sprintf("pr-%d", run.PR), false, "in_progress", url)
				if id != 0 {
					if perr := r.Deployments.PutDeployment(ctx, rel, run.Repo, run.Installation, id); perr != nil {
						return perr
					}
				}
				if err != nil {
					return err
				}
			}
			return r.upsertComment(ctx, run, url)
		}})
}

func (r *Reporter) upsertComment(ctx context.Context, run pipeline.Run, url string) error {
	app, tok, err := r.token(ctx, run.Repo, run.Installation)
	if err != nil {
		return err
	}
	short := run.SHA
	if len(short) > 7 {
		short = short[:7]
	}
	body := fmt.Sprintf("%s\n**Preview:** %s\n\nBuilt from %s by Zyphron (run `%s`).", previewMarker, url, short, run.ID)
	issue := fmt.Sprintf("/repos/%s/issues/%d/comments", run.Repo, run.PR)
	for page := 1; page <= 10; page++ {
		var comments []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			App  *struct {
				ID int64 `json:"id"`
			} `json:"performed_via_github_app"`
		}
		if err := app.do(ctx, http.MethodGet, fmt.Sprintf("%s?per_page=100&page=%d", issue, page), "token "+tok, nil, &comments); err != nil {
			return err
		}
		for _, c := range comments {
			if c.App != nil && c.App.ID == app.ID && strings.HasPrefix(c.Body, previewMarker) {
				return app.do(ctx, http.MethodPatch, fmt.Sprintf("/repos/%s/issues/comments/%d", run.Repo, c.ID), "token "+tok,
					map[string]string{"body": body}, nil)
			}
		}
		if len(comments) < 100 {
			break
		}
	}
	return app.do(ctx, http.MethodPost, issue, "token "+tok, map[string]string{"body": body}, nil)
}
