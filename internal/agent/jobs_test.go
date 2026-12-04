package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// jobServer is the server's job API, in memory: it hands out the queued jobs
// once, collects logs and results, and cancels a job when asked to.
type jobServer struct {
	mu      sync.Mutex
	queue   []plan.Job
	logs    map[string]string
	results chan jobOutcome
	cancel  map[string]bool
	// cancelWhen cancels a job once its logs contain this text.
	cancelWhen string
}

type jobOutcome struct {
	id  string
	res plan.JobResult
}

func newJobServer(t *testing.T, jobs ...plan.Job) (*jobServer, string) {
	t.Helper()
	s := &jobServer{queue: jobs, logs: map[string]string{}, results: make(chan jobOutcome, 10), cancel: map[string]bool{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return s, srv.URL
}

func (s *jobServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer agent-t" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/agent/jobs"), "/")
	switch {
	case r.Method == "GET" && r.URL.Path == "/v1/agent/jobs":
		if len(s.queue) == 0 {
			s.mu.Unlock()
			time.Sleep(50 * time.Millisecond)
			s.mu.Lock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		j := s.queue[0]
		s.queue = s.queue[1:]
		_ = json.NewEncoder(w).Encode(j)
	case r.Method == "POST" && len(parts) == 3 && parts[2] == "logs":
		b, _ := io.ReadAll(r.Body)
		s.logs[parts[1]] += string(b)
		if s.cancelWhen != "" && strings.Contains(s.logs[parts[1]], s.cancelWhen) {
			s.cancel[parts[1]] = true
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"cancelled": s.cancel[parts[1]]})
	case r.Method == "POST" && len(parts) == 3 && parts[2] == "result":
		var res plan.JobResult
		_ = json.NewDecoder(r.Body).Decode(&res)
		s.results <- jobOutcome{parts[1], res}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *jobServer) log(id string) string { s.mu.Lock(); defer s.mu.Unlock(); return s.logs[id] }

func (s *jobServer) wait(t *testing.T, d time.Duration) jobOutcome {
	t.Helper()
	select {
	case o := <-s.results:
		return o
	case <-time.After(d):
		t.Fatal("no job result")
		return jobOutcome{}
	}
}

// recordingRunner is a JobRunner that records the job and plays a script.
type recordingRunner struct {
	mu   sync.Mutex
	got  []runtime.Job
	play func(j runtime.Job, stdout, stderr io.Writer) int
}

func (r *recordingRunner) RunJob(_ context.Context, j runtime.Job, _ io.Reader, stdout, stderr io.Writer) (int, error) {
	r.mu.Lock()
	r.got = append(r.got, j)
	r.mu.Unlock()
	return r.play(j, stdout, stderr), nil
}

func startWorker(t *testing.T, url string, jobs *recordingRunnerOrReal, sourceRoot string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := &jobWorker{
		RT: jobs.rt, Jobs: jobs.runner, Client: func() (Client, bool) { return Client{BaseURL: url, Token: "agent-t"}, true },
		Dir: t.TempDir(), SourceRoot: sourceRoot, LongPoll: time.Second, Heartbeat: 100 * time.Millisecond,
		RetryMin: 50 * time.Millisecond, RetryMax: 200 * time.Millisecond,
	}
	go w.Loop(ctx)
}

// recordingRunnerOrReal is the runtime and runner a worker uses.
type recordingRunnerOrReal struct {
	rt     runtime.Runtime
	runner interface {
		RunJob(context.Context, runtime.Job, io.Reader, io.Writer, io.Writer) (int, error)
	}
}

func checkout(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "run1")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("from the checkout\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestAgentRunsJobAndStreamsLogs(t *testing.T) {
	root := t.TempDir()
	src := checkout(t, root)
	srv, url := newJobServer(t, plan.Job{ID: "j1", Image: "alpine:3.22", Cmd: []string{"sh", "-c", "run"}, SourceDir: src,
		Env: map[string]string{"CI": "true"}})
	fake := runtime.NewFake()
	fake.AddImage("alpine:3.22")
	var copyDir string
	runner := &recordingRunner{play: func(j runtime.Job, stdout, stderr io.Writer) int {
		host, _, _ := strings.Cut(j.Binds[0], ":")
		copyDir = host
		b, _ := os.ReadFile(filepath.Join(host, "hello.txt"))
		_, _ = stdout.Write(b)
		_, _ = stderr.Write([]byte("a warning\n"))
		_ = os.WriteFile(filepath.Join(host, "build-output"), []byte("x"), 0o600) // the job writes to its copy
		return 3
	}}
	startWorker(t, url, &recordingRunnerOrReal{rt: fake, runner: runner}, root)

	o := srv.wait(t, 10*time.Second)
	if o.id != "j1" || o.res.ExitCode != 3 || o.res.Error != "" {
		t.Fatalf("result %+v", o)
	}
	if l := srv.log("j1"); !strings.Contains(l, "from the checkout") || !strings.Contains(l, "a warning") {
		t.Fatalf("logs %q", l)
	}
	j := runner.got[0]
	if j.Workdir != "/src" || len(j.Binds) != 1 || !strings.HasSuffix(j.Binds[0], ":/src") || j.Env["CI"] != "true" {
		t.Fatalf("job %+v", j)
	}
	if j.MemoryMB != 2048 || j.CPUs != 1 || j.CPUShares <= 0 || j.CPUShares >= 1024 || j.Labels[LabelTestJob] != "j1" || j.Network != "" {
		t.Fatalf("limits, weight, label or network: %+v", j)
	}
	if strings.Contains(strings.Join(j.Binds, " "), "docker.sock") {
		t.Fatalf("the Docker socket is mounted: %v", j.Binds)
	}
	if _, err := os.Stat(filepath.Join(src, "build-output")); err == nil {
		t.Fatal("the job wrote into the server's checkout, not a copy")
	}
	if _, err := os.Stat(copyDir); err == nil {
		t.Fatalf("the copy %s was left behind", copyDir)
	}
}

func TestJobSourceOutsideRootRefused(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	srv, url := newJobServer(t, plan.Job{ID: "j2", Image: "alpine:3.22", Cmd: []string{"true"}, SourceDir: elsewhere},
		plan.Job{ID: "j3", Image: "alpine:3.22", Cmd: []string{"true"}, SourceDir: root + "/../" + filepath.Base(elsewhere)})
	runner := &recordingRunner{play: func(runtime.Job, io.Writer, io.Writer) int { return 0 }}
	startWorker(t, url, &recordingRunnerOrReal{rt: runtime.NewFake(), runner: runner}, root)
	for range 2 {
		if o := srv.wait(t, 10*time.Second); o.res.ExitCode != -1 || !strings.Contains(o.res.Error, "outside") {
			t.Fatalf("result %+v", o)
		}
	}
	if len(runner.got) != 0 {
		t.Fatalf("ran %d jobs with a source outside %s", len(runner.got), root)
	}
}
