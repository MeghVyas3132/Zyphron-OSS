package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/build"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// memStore keeps runs in memory.
type memStore struct {
	mu      sync.Mutex
	seq     int
	runs    map[string]*Run
	steps   map[string]map[string]string
	logs    map[string]string
	require bool
	down    int // so many more writes of a state fail
}

// write is false while the database is away; the caller holds mu.
func (m *memStore) write() error {
	if m.down > 0 {
		m.down--
		return errors.New("the database system is starting up")
	}
	return nil
}

func newMemStore() *memStore {
	return &memStore{runs: map[string]*Run{}, steps: map[string]map[string]string{}, logs: map[string]string{}}
}

func (m *memStore) CreateRun(_ context.Context, r Run) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	r.ID = fmt.Sprintf("run%d", m.seq)
	r.Status = StatusQueued
	m.runs[r.ID] = &r
	m.steps[r.ID] = map[string]string{}
	for _, s := range Steps {
		m.steps[r.ID][s] = StatusQueued
	}
	return r.ID, nil
}

func (m *memStore) Superseded(_ context.Context, project, service, branch, ref string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.runs {
		if r.Project == project && r.Service == service && r.Branch == branch && r.Before == ref {
			return true, nil
		}
	}
	return false, nil
}

func (m *memStore) SetRun(_ context.Context, id, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.write(); err != nil {
		return err
	}
	m.runs[id].Status = status
	return nil
}

func (m *memStore) SetSHA(_ context.Context, id, sha string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs[id].SHA = sha
	return nil
}

func (m *memStore) SetStep(_ context.Context, id, step, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.write(); err != nil {
		return err
	}
	m.steps[id][step] = status
	return nil
}

func (m *memStore) AppendLog(_ context.Context, id, step string, b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logs[id] += string(b)
	return nil
}

func (m *memStore) RequireTests(context.Context, string, string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.require, nil
}

func (m *memStore) status(id string) (string, map[string]string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runs[id].Status, maps(m.steps[id]), m.logs[id]
}

func maps(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		out[k] = v
	}
	return out
}

// fakeSource writes files into the checkout.
type fakeSource struct{ files map[string]string }

func (f fakeSource) Fetch(_ context.Context, _ Request, dir string) (string, error) {
	for name, body := range f.files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			return "", err
		}
	}
	return "abc123", nil
}

// fakeJobs passes or fails each test command; block makes jobs wait for ctx.
type fakeJobs struct {
	mu    sync.Mutex
	ran   []plan.Job
	fail  bool
	block bool
	began chan struct{}
}

func (f *fakeJobs) Run(ctx context.Context, j plan.Job, logs io.Writer) (plan.JobResult, error) {
	f.mu.Lock()
	f.ran = append(f.ran, j)
	block, fail := f.block, f.fail
	f.mu.Unlock()
	_, _ = fmt.Fprintf(logs, "running %s\n", strings.Join(j.Cmd, " "))
	if f.began != nil {
		select {
		case f.began <- struct{}{}:
		default:
		}
	}
	if block {
		<-ctx.Done()
		return plan.JobResult{ExitCode: -1, Error: "cancelled"}, nil
	}
	if fail {
		return plan.JobResult{ExitCode: 1}, nil
	}
	return plan.JobResult{}, nil
}

type fakeBuilder struct {
	mu     sync.Mutex
	images []string
}

func (f *fakeBuilder) CheckArch(context.Context, build.Spec) error { return nil }
func (f *fakeBuilder) Build(_ context.Context, _ build.Spec, _ string, image string, logs io.Writer) (string, error) {
	f.mu.Lock()
	f.images = append(f.images, image)
	f.mu.Unlock()
	_, _ = io.WriteString(logs, "=> built\n")
	return "sha256:feed", nil
}

type fakeReleaser struct {
	mu       sync.Mutex
	releases []string
}

func (f *fakeReleaser) CreateRelease(_ context.Context, project, service, image, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, project+"/"+service+" "+image)
	return "r1", nil
}

type rig struct {
	store *memStore
	jobs  *fakeJobs
	bld   *fakeBuilder
	rel   *fakeReleaser
	r     *Runner
}

func newRig(t *testing.T, files map[string]string) *rig {
	t.Helper()
	g := &rig{store: newMemStore(), jobs: &fakeJobs{}, bld: &fakeBuilder{}, rel: &fakeReleaser{}}
	g.r = &Runner{Store: g.store, Source: fakeSource{files: files}, Jobs: g.jobs, Builder: g.bld, Releaser: g.rel,
		SourceRoot: t.TempDir(), PushRepo: "zyphron-registry:5000", PullRepo: "127.0.0.1:5000"}
	return g
}

var nodeApp = map[string]string{
	"package.json":      `{"name":"x","scripts":{"start":"node index.js","test":"node --test"},"dependencies":{"express":"5.1.0"}}`,
	"package-lock.json": `{}`,
	"index.js":          `require("express")().listen(3000)`,
}

func waitDone(t *testing.T, g *rig, id string) (string, map[string]string, string) {
	t.Helper()
	g.r.Wait(id)
	return g.store.status(id)
}

func TestPipelineRunsStepsInOrder(t *testing.T) {
	g := newRig(t, nodeApp)
	id, err := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "main"})
	if err != nil {
		t.Fatal(err)
	}
	st, steps, logs := waitDone(t, g, id)
	if st != StatusPassed {
		t.Fatalf("run %s, steps %v\n%s", st, steps, logs)
	}
	for _, s := range Steps {
		if steps[s] != StatusPassed {
			t.Fatalf("step %s is %s\n%s", s, steps[s], logs)
		}
	}
	if len(g.jobs.ran) != 1 || !slices.Equal(g.jobs.ran[0].Cmd, []string{"sh", "-c", "npm ci && npm run test"}) || g.jobs.ran[0].SourceDir == "" {
		t.Fatalf("test jobs %+v", g.jobs.ran)
	}
	if !strings.HasPrefix(g.jobs.ran[0].SourceDir, g.r.SourceRoot) {
		t.Fatalf("checkout %s is outside the source root %s", g.jobs.ran[0].SourceDir, g.r.SourceRoot)
	}
	if !slices.Equal(g.bld.images, []string{"zyphron-registry:5000/shop/web:" + id}) {
		t.Fatalf("built %v", g.bld.images)
	}
	if !slices.Equal(g.rel.releases, []string{"shop/web 127.0.0.1:5000/shop/web@sha256:feed"}) {
		t.Fatalf("released %v", g.rel.releases)
	}
	if sha := g.store.runs[id].SHA; sha != "abc123" {
		t.Fatalf("run's commit %q", sha)
	}
	if !strings.Contains(logs, "npm run test") || !strings.Contains(logs, "=> built") || !strings.Contains(logs, "abc123") {
		t.Fatalf("logs:\n%s", logs)
	}
	if entries, _ := os.ReadDir(g.r.SourceRoot); len(entries) != 0 {
		t.Fatalf("checkout left behind: %v", entries)
	}
}

func TestFailingTestBlocksBuildAndDeploy(t *testing.T) {
	g := newRig(t, nodeApp)
	g.jobs.fail = true
	id, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "main"})
	st, steps, _ := waitDone(t, g, id)
	if st != StatusFailed || steps[StepTest] != StatusFailed || steps[StepBuild] != StatusSkipped || steps[StepRelease] != StatusSkipped {
		t.Fatalf("run %s, steps %v", st, steps)
	}
	if len(g.bld.images) != 0 || len(g.rel.releases) != 0 {
		t.Fatalf("built %v, released %v", g.bld.images, g.rel.releases)
	}
}

func TestNoTestsWarnsAndContinues(t *testing.T) {
	static := map[string]string{"Dockerfile": "FROM nginx:1.29-alpine\nEXPOSE 80\n"}
	g := newRig(t, static)
	id, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "main"})
	st, steps, logs := waitDone(t, g, id)
	if st != StatusPassed || steps[StepTest] != StatusSkipped || !strings.Contains(logs, "no tests") || len(g.rel.releases) != 1 {
		t.Fatalf("run %s, steps %v, releases %v\n%s", st, steps, g.rel.releases, logs)
	}

	// With "require passing tests" the same repository does not deploy.
	g = newRig(t, static)
	g.store.require = true
	id, _ = g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "main"})
	st, steps, logs = waitDone(t, g, id)
	if st != StatusFailed || steps[StepTest] != StatusFailed || len(g.bld.images) != 0 || !strings.Contains(logs, "require") {
		t.Fatalf("run %s, steps %v\n%s", st, steps, logs)
	}
}

func TestNewPushCancelsSupersededRun(t *testing.T) {
	g := newRig(t, nodeApp)
	g.r.Concurrency = 3 // this test is about superseding, not the queue
	g.jobs.block, g.jobs.began = true, make(chan struct{}, 1)
	old, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "a"})
	<-g.jobs.began
	other, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "dev", Ref: "d"})
	<-g.jobs.began
	g.jobs.mu.Lock()
	g.jobs.block = false
	g.jobs.mu.Unlock()
	newer, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "b"})

	if st, steps, _ := waitDone(t, g, old); st != StatusCancelled || steps[StepTest] != StatusCancelled || steps[StepRelease] != StatusSkipped {
		t.Fatalf("superseded run: %s %v", st, steps)
	}
	if st, _, logs := waitDone(t, g, newer); st != StatusPassed {
		t.Fatalf("newer run: %s\n%s", st, logs)
	}
	// Another branch is not superseded.
	if st, _, _ := g.store.status(other); st != StatusRunning {
		t.Fatalf("run on another branch is %s", st)
	}
	g.r.Cancel(other)
	g.r.Wait(other)
}

// Webhooks can arrive out of order: a push whose commit a newer push already
// replaced (the newer one's "before") starts nothing and cancels nothing. A
// force push back to that commit is meant, and runs.
func TestOlderPushArrivingLateIsIgnored(t *testing.T) {
	g := newRig(t, nodeApp)
	g.r.Concurrency = 3
	g.jobs.block, g.jobs.began = true, make(chan struct{}, 1)
	newer, err := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "b", Before: "a"})
	if err != nil {
		t.Fatal(err)
	}
	<-g.jobs.began
	if _, err := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "a", Before: "0"}); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("late older push: %v", err)
	}
	if st, _, _ := g.store.status(newer); st != StatusRunning {
		t.Fatalf("the newer run is %s", st)
	}
	g.jobs.mu.Lock()
	g.jobs.block = false
	g.jobs.mu.Unlock()
	forced, err := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "a", Before: "b", Forced: true})
	if err != nil {
		t.Fatalf("force push back: %v", err)
	}
	if st, _, logs := waitDone(t, g, forced); st != StatusPassed {
		t.Fatalf("forced run: %s\n%s", st, logs)
	}
}

func TestCancelledRunNeverReleases(t *testing.T) {
	g := newRig(t, nodeApp)
	g.jobs.block, g.jobs.began = true, make(chan struct{}, 1)
	id, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "manual", Ref: "main"})
	<-g.jobs.began
	if !g.r.Cancel(id) {
		t.Fatal("cancel found no run")
	}
	st, steps, _ := waitDone(t, g, id)
	if st != StatusCancelled || len(g.bld.images) != 0 || len(g.rel.releases) != 0 || steps[StepBuild] != StatusSkipped {
		t.Fatalf("run %s, steps %v, built %v, released %v", st, steps, g.bld.images, g.rel.releases)
	}
	if g.r.Cancel(id) {
		t.Fatal("cancelled a finished run")
	}
}

func TestFailedCheckoutStops(t *testing.T) {
	g := newRig(t, nodeApp)
	g.r.Source = errSource{}
	id, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "manual", Ref: "nope"})
	st, steps, logs := waitDone(t, g, id)
	if st != StatusFailed || steps[StepCheckout] != StatusFailed || steps[StepTest] != StatusSkipped || !strings.Contains(logs, "no such ref") {
		t.Fatalf("run %s, steps %v\n%s", st, steps, logs)
	}
}

type errSource struct{}

func (errSource) Fetch(context.Context, Request, string) (string, error) {
	return "", errors.New("no such ref")
}

var _ = time.Second

// A pull request's run builds and tests but never releases to production:
// it goes to its preview (when previews are set up).
func TestPRRunNeverReleasesToProduction(t *testing.T) {
	g := newRig(t, nodeApp)
	id, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "pr", PR: 12, Branch: "pr-12", Ref: "abc"})
	st, steps, logs := waitDone(t, g, id)
	if st != StatusPassed || steps[StepBuild] != StatusPassed || steps[StepRelease] != StatusSkipped || len(g.rel.releases) != 0 {
		t.Fatalf("run %s, steps %v, releases %v\n%s", st, steps, g.rel.releases, logs)
	}

	var previews []string
	g = newRig(t, nodeApp)
	g.r.Preview = func(_ context.Context, req Request, image string, env map[string]string) (string, string, error) {
		previews = append(previews, fmt.Sprintf("%s/%s#%d %s %v", req.Project, req.Service, req.PR, image, env))
		return "https://pr-12-shop.example.test", "rp1", nil
	}
	id, _ = g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "pr", PR: 12, Branch: "pr-12", Ref: "abc"})
	st, steps, logs = waitDone(t, g, id)
	if st != StatusPassed || steps[StepRelease] != StatusPassed || len(g.rel.releases) != 0 ||
		len(previews) != 1 || previews[0] != "shop/web#12 127.0.0.1:5000/shop/pr12-web@sha256:feed map[]" || !strings.Contains(logs, "https://pr-12-shop.example.test") {
		t.Fatalf("run %s, steps %v, previews %v, releases %v\n%s", st, steps, previews, g.rel.releases, logs)
	}
}

type recordingObserver struct {
	mu     sync.Mutex
	events []string
}

func (o *recordingObserver) add(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, s)
}

func (o *recordingObserver) StepChanged(r Run, step, status string) {
	o.add(fmt.Sprintf("%s %s %s sha=%s", r.ID, step, status, r.SHA))
}
func (o *recordingObserver) Released(r Run, rel string) {
	o.add(fmt.Sprintf("%s released %s", r.ID, rel))
}
func (o *recordingObserver) Previewed(r Run, rel, url string) {
	o.add(fmt.Sprintf("%s preview %s %s pr=%d", r.ID, rel, url, r.PR))
}

// The observer (GitHub status) hears every step with the commit, the
// release and the preview.
func TestObserverSeesStepsReleaseAndPreview(t *testing.T) {
	g := newRig(t, nodeApp)
	obs := &recordingObserver{}
	g.r.Observer = obs
	id, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "main"})
	waitDone(t, g, id)
	got := strings.Join(obs.events, "\n")
	for _, want := range []string{
		id + " checkout running sha=",
		id + " test running sha=abc123", id + " test passed sha=abc123",
		id + " build running sha=abc123", id + " build passed sha=abc123",
		id + " released r1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("observer lacks %q:\n%s", want, got)
		}
	}
	g.r.Preview = func(context.Context, Request, string, map[string]string) (string, string, error) {
		return "https://pr-3.example.test", "rp1", nil
	}
	id, _ = g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "pr", PR: 3, Branch: "pr-3", Ref: "abc"})
	waitDone(t, g, id)
	if got := strings.Join(obs.events, "\n"); !strings.Contains(got, id+" preview rp1 https://pr-3.example.test pr=3") {
		t.Fatalf("no preview event:\n%s", got)
	}
}

// zyphron.yaml can turn previews off, or override env in them; a pull
// request's image goes to its own repository.
func TestPreviewSettingsFromZyphronYAML(t *testing.T) {
	withYAML := func(preview string) map[string]string {
		files := map[string]string{"zyphron.yaml": "preview:\n" + preview}
		for k, v := range nodeApp {
			files[k] = v
		}
		return files
	}
	var got []string
	preview := func(_ context.Context, _ Request, image string, env map[string]string) (string, string, error) {
		got = append(got, fmt.Sprintf("%s %v", image, env))
		return "https://pr-5-shop.example.test", "rp1", nil
	}
	g := newRig(t, withYAML("  env:\n    MODE: preview\n"))
	g.r.Preview = preview
	id, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "pr", PR: 5, Branch: "pr-5", Ref: "abc"})
	if st, _, logs := waitDone(t, g, id); st != StatusPassed || len(got) != 1 || got[0] != "127.0.0.1:5000/shop/pr5-web@sha256:feed map[MODE:preview]" ||
		!slices.Contains(g.bld.built(), "zyphron-registry:5000/shop/pr5-web:"+id) {
		t.Fatalf("run %s, previews %v, built %v\n%s", st, got, g.bld.built(), logs)
	}

	g = newRig(t, withYAML("  enabled: false\n"))
	g.r.Preview = preview
	id, _ = g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "pr", PR: 5, Branch: "pr-5", Ref: "abc"})
	st, steps, logs := waitDone(t, g, id)
	if st != StatusPassed || steps[StepRelease] != StatusSkipped || len(got) != 1 || !strings.Contains(logs, "previews are off") {
		t.Fatalf("previews off: run %s, steps %v, previews %v\n%s", st, steps, got, logs)
	}
}

func (f *fakeBuilder) built() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.images)
}

// One run at a time by default (BuildKit and the agent's job slot are shared):
// the next waits queued, and a queued run superseded by a newer push ends
// cancelled without running anything.
func TestOneRunAtATime(t *testing.T) {
	g := newRig(t, nodeApp)
	g.jobs.block, g.jobs.began = true, make(chan struct{}, 4)
	first, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "a"})
	<-g.jobs.began
	second, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "api", Trigger: "push", Branch: "main", Ref: "a"})
	queuedOld, _ := g.r.Start(context.Background(), Request{Project: "blog", Service: "web", Trigger: "push", Branch: "main", Ref: "a"})
	queuedNew, _ := g.r.Start(context.Background(), Request{Project: "blog", Service: "web", Trigger: "push", Branch: "main", Ref: "b"})
	time.Sleep(200 * time.Millisecond)
	g.jobs.mu.Lock()
	ran := len(g.jobs.ran)
	g.jobs.mu.Unlock()
	if ran != 1 {
		t.Fatalf("%d test jobs started while a run was going, want 1", ran)
	}
	if st, _, _ := g.store.status(second); st != StatusQueued {
		t.Fatalf("second run is %s, want queued", st)
	}
	if st, steps, _ := waitDone(t, g, queuedOld); st != StatusCancelled || steps[StepCheckout] != StatusCancelled ||
		steps[StepRelease] != StatusSkipped {
		t.Fatalf("superseded queued run: %s %v", st, steps)
	}
	g.jobs.mu.Lock()
	g.jobs.block = false
	g.jobs.mu.Unlock()
	g.r.Cancel(first)
	for _, id := range []string{second, queuedNew} {
		if st, _, logs := waitDone(t, g, id); st != StatusPassed {
			t.Fatalf("run %s: %s\n%s", id, st, logs)
		}
	}
	g.jobs.mu.Lock()
	defer g.jobs.mu.Unlock()
	if len(g.jobs.ran) != 3 {
		t.Fatalf("%d test jobs, want 3 (the superseded queued run runs none)", len(g.jobs.ran))
	}
}

// Closing a pull request stops its runs (queued or going): a run must not
// deploy a preview of a closed pull request.
func TestCancelPRStopsThatPRsRuns(t *testing.T) {
	g := newRig(t, nodeApp)
	g.r.Concurrency = 3
	g.jobs.block, g.jobs.began = true, make(chan struct{}, 3)
	pr7, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "pr", Branch: "pr-7", PR: 7, Ref: "a"})
	pr8, _ := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "pr", Branch: "pr-8", PR: 8, Ref: "a"})
	other, _ := g.r.Start(context.Background(), Request{Project: "blog", Service: "web", Trigger: "pr", Branch: "pr-7", PR: 7, Ref: "a"})
	for range 3 {
		<-g.jobs.began
	}
	if n := g.r.CancelPR("shop", "web", 7); n != 1 {
		t.Fatalf("cancelled %d runs, want 1", n)
	}
	if st, _, _ := waitDone(t, g, pr7); st != StatusCancelled {
		t.Fatalf("PR 7's run is %s", st)
	}
	for _, id := range []string{pr8, other} {
		if st, _, _ := g.store.status(id); st != StatusRunning {
			t.Fatalf("run %s of another pull request is %s", id, st)
		}
		g.r.Cancel(id)
		g.r.Wait(id)
	}
}

// A release records the stack its build detected, so a service that sets no
// limits gets its stack's.
func TestReleaseRecordsStack(t *testing.T) {
	g := newRig(t, nodeApp)
	var got []string
	g.r.SetDetected = func(_ context.Context, project, service, stack string, port int) error {
		got = append(got, fmt.Sprintf("%s/%s=%s:%d", project, service, stack, port))
		return nil
	}
	id, err := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "push", Branch: "main", Ref: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if st, _, logs := waitDone(t, g, id); st != StatusPassed {
		t.Fatalf("run %s\n%s", st, logs)
	}
	if !slices.Equal(got, []string{"shop/web=express:3000"}) {
		t.Fatalf("stack %v", got)
	}
}

// A database that restarts just as a run ends does not leave it "running".
func TestRunEndsAlthoughTheDatabaseIsAway(t *testing.T) {
	g := newRig(t, nodeApp)
	g.jobs.block, g.jobs.began = true, make(chan struct{}, 1)
	id, err := g.r.Start(context.Background(), Request{Project: "shop", Service: "web", Trigger: "manual", Ref: "main"})
	if err != nil {
		t.Fatal(err)
	}
	<-g.jobs.began
	g.store.mu.Lock()
	g.store.down = 2
	g.store.mu.Unlock()
	g.r.Cancel(id)
	if st, steps, _ := waitDone(t, g, id); st != StatusCancelled || steps[StepTest] != StatusCancelled {
		t.Fatalf("run %s, steps %v", st, steps)
	}
}
