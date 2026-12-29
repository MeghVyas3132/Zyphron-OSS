//go:build integration

package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/build"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cli"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/registry"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// gitRepo is the repository the fake GitHub serves: the flaky test app as Go
// source, with a test the pipeline runs.
type gitRepo struct {
	t   *testing.T
	dir string
}

func newGitRepo(t *testing.T) *gitRepo {
	r := &gitRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.git("config", "user.email", "e2e@zyphron.test")
	r.git("config", "user.name", "e2e")
	return r
}

func (r *gitRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes the app answering "version <version>" and failing rate of
// requests, and returns the commit's sha. Its unit test passes either way:
// the failure only shows under traffic.
func (r *gitRepo) commit(version, rate string) string {
	r.t.Helper()
	src, err := os.ReadFile("testdata/flaky/main.go")
	if err != nil {
		r.t.Fatal(err)
	}
	app := strings.Replace(string(src), `os.Getenv("VERSION")`, `"`+version+`"`, 1)
	app = strings.Replace(app, `strconv.ParseFloat(os.Getenv("FAIL_RATE"), 64)`, `strconv.ParseFloat("`+rate+`", 64)`, 1)
	files := map[string]string{
		"main.go":      app,
		"go.mod":       "module flaky\n\ngo 1.25\n",
		"main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestBuilds(t *testing.T) {}\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(r.dir, name), []byte(body), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", version)
	return r.git("rev-parse", "HEAD")
}

// fakeGitHub serves the repository and records what Zyphron reports.
type fakeGitHub struct {
	repo  *gitRepo
	mu    sync.Mutex
	calls []ghCall
	next  int64
}

type ghCall struct {
	Method, Path string
	Body         map[string]any
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const prefix = "/repos/acme/demo"
	switch {
	case r.URL.Path == "/app/installations/7/access_tokens":
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token":"ghs_e2e","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		return
	case r.Header.Get("Authorization") != "token ghs_e2e":
		http.Error(w, "bad credentials", http.StatusUnauthorized)
		return
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, prefix+"/commits/"):
		sha := f.repo.git("rev-parse", strings.TrimPrefix(r.URL.Path, prefix+"/commits/")+"^{commit}")
		_, _ = w.Write([]byte(sha))
		return
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, prefix+"/tarball/"):
		sha := strings.TrimPrefix(r.URL.Path, prefix+"/tarball/")
		cmd := exec.Command("git", "archive", "--format=tar.gz", "--prefix=acme-demo-"+sha[:7]+"/", sha)
		cmd.Dir = f.repo.dir
		out, err := cmd.Output()
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		_, _ = w.Write(out)
		return
	}
	var body map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, ghCall{r.Method, r.URL.Path, body})
	f.next++
	if r.Method == "GET" { // the pull request's comments
		var comments []map[string]any
		for _, c := range f.calls {
			if c.Method == "POST" && strings.HasSuffix(c.Path, "/comments") {
				comments = append(comments, map[string]any{"id": 1000, "body": c.Body["body"], "performed_via_github_app": map[string]any{"id": 42}})
			}
		}
		_ = json.NewEncoder(w).Encode(comments)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(w, `{"id":%d}`, f.next)
}

// find returns the recorded calls whose method and path match.
func (f *fakeGitHub) find(method, pathSuffix string) []ghCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ghCall
	for _, c := range f.calls {
		if c.Method == method && strings.HasSuffix(c.Path, pathSuffix) {
			out = append(out, c)
		}
	}
	return out
}

// hookStore is the webhook's view of the database.
type hookStore struct {
	*db.DB
	secret []byte
}

func (h hookStore) WebhookSecret(context.Context) ([]byte, error) { return h.secret, nil }

func (h hookStore) LinksForRepo(ctx context.Context, repo string) ([]github.Link, error) {
	links, err := h.DB.LinksForRepo(ctx, repo)
	out := make([]github.Link, 0, len(links))
	for _, l := range links {
		out = append(out, github.Link(l))
	}
	return out, err
}

type noApp struct{}

func (noApp) Convert(context.Context, string) (github.Credentials, error) {
	return github.Credentials{}, github.ErrNotSetUp
}
func (noApp) Save(context.Context, github.Credentials) error { return nil }
func (noApp) Repos(context.Context) ([]github.Repo, error)   { return nil, github.ErrNotSetUp }

type fanOut []api.Notifier

func (f fanOut) Notify(evs []release.Event) {
	for _, n := range f {
		n.Notify(evs)
	}
}

func TestE2EPipelines(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = scope(t) // this test's agent leaves other tests' containers alone
	suffix := time.Now().Format("150405")
	project := "pipe" + suffix
	host := project + ".e2e.test"
	t.Cleanup(func() {
		obs, _ := rt.List(context.Background())
		for _, o := range obs {
			if strings.HasPrefix(o.Labels[agent.LabelService], project+"-") {
				_ = rt.Remove(context.Background(), o.ID)
			}
		}
	})
	netName := "zyphron-e2e-pipe-" + suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	dropNetwork(t, rt, netName)

	// Registry and builder.
	zotURL, zotName := testutil.StartZot(t, registry.ZotImage, netName)
	bkAddr := testutil.StartBuildKit(t, "moby/buildkit:v0.35.1-rootless", netName)

	// GitHub: a repository and the app's API.
	repo := newGitRepo(t)
	gh := &fakeGitHub{repo: repo}
	ghSrv := httptest.NewServer(gh)
	defer ghSrv.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := &github.App{ID: 42, Key: key, API: ghSrv.URL}
	secret := []byte("e2e-webhook-secret")

	// Server: Postgres, API, pipelines, GitHub, email through Mailpit.
	pgURL, _ := testutil.StartPostgres(t)
	store, err := db.Open(ctx, pgURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ownerTok, _ := store.CreateToken(ctx, db.KindOwner)
	agentTok, _ := store.CreateToken(ctx, db.KindAgent)
	smtpAddr, mailAPI := testutil.StartMailpit(t)
	mailer := &notify.Notifier{Mailer: &notify.SMTP{URL: "smtp://" + smtpAddr}, From: "Zyphron <ops@zyphron.test>",
		To: []string{"owner@example.com"}, Kinds: []string{release.KindRolledBack}, Feed: store, Timeline: store.ReleaseTimeline}
	go mailer.Run(ctx)
	reporter := &github.Reporter{Apps: github.Static(app), Logs: store, Deployments: store, Feed: store, Backoff: 200 * time.Millisecond}
	defer reporter.Close()
	sources := t.TempDir()
	runner := &pipeline.Runner{Store: pipeline.DBStore{DB: store}, Source: github.Source{Apps: github.Static(app)},
		Jobs: pipeline.AgentJobs{DB: store}, Builder: build.Builder{Addr: bkAddr}, SourceRoot: sources,
		PushRepo: zotName + ":5000", PullRepo: strings.TrimPrefix(zotURL, "http://"), Observer: reporter}
	hook := &github.Webhook{Store: hookStore{DB: store, secret: secret}, Runs: runner}
	handler, releaser := api.NewServer(api.Config{Store: store, Model: store, Jobs: store, Runs: runner, RunStore: store,
		Notifier: fanOut{mailer, reporter},
		GitHub:   &api.GitHubConfig{PublicURL: "https://zyphron.e2e.test", App: noApp{}, Links: store, Webhook: hook},
		Base:     compile.Base{Domain: "e2e.test", Network: netName, DefaultMemoryMB: 64},
		PreviewGone: func(ctx context.Context, p, s string) {
			_ = registry.Retain(ctx, registry.Client{Base: zotURL}, p+"/"+s, nil)
		}})
	runner.Releaser, runner.Preview, hook.PRs = releaser, releaser.Preview, releaser
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// Edge: Caddy writing its access log where the agent reads it.
	logDir := t.TempDir()
	adminPort, httpPort, probePort := testutil.FreePort(t), testutil.FreePort(t), testutil.FreePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}`
	caddy := plan.Container{Service: "caddy", Name: "zy-e2e-pipe-caddy-" + suffix, Image: "caddy:2.11-alpine", Networks: []string{netName},
		Command: []string{"sh", "-c", "echo '" + boot + "' > /tmp/b.json && caddy run --config /tmp/b.json"},
		Volumes: []plan.Mount{{Source: logDir, Target: "/logs"}},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: httpPort, Container: 80},
			{HostIP: "127.0.0.1", Host: probePort, Container: 2020}}}
	if err := rt.Pull(ctx, caddy.Image); err != nil {
		t.Fatal(err)
	}
	cid, err := rt.Create(ctx, caddy, map[string]string{"zyphron.test": "e2e"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), cid) })
	if err := rt.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}
	admin := proxy.Client{Admin: "http://" + origin}
	waitFor(t, 30*time.Second, "caddy admin", func() bool { _, err := admin.Current(ctx); return err == nil })

	// Agent, which also runs the test jobs.
	agentCtx, stopAgent := context.WithCancel(ctx)
	agentDone := make(chan struct{})
	defer func() { stopAgent(); <-agentDone }()
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx, agent.Config{Edge: "zy-e2e-pipe-caddy-" + suffix,
			ServerURL: srv.URL, Token: agentTok, StatePath: filepath.Join(t.TempDir(), "plan.json"),
			Interval: 2 * time.Second, LongPoll: 5 * time.Second, RetryMin: 200 * time.Millisecond, RetryMax: time.Second,
			Runtime: rt, Jobs: rt, JobSourceRoot: sources, JobHeartbeat: 500 * time.Millisecond,
			Probe: proxy.Prober{Addr: fmt.Sprintf("http://127.0.0.1:%d", probePort)}, AccessLog: filepath.Join(logDir, "access.log"),
			ReleaseTick: 500 * time.Millisecond,
			Reconcile:   agent.Options{HealthTimeout: 30 * time.Second, PollEvery: 200 * time.Millisecond, StopTimeout: 5 * time.Second},
			Proxy: &proxy.Applier{Client: admin, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
				Options: proxy.Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80,
					AccessLog: true, AccessLogFile: "/logs/access.log", ProbeListen: "0.0.0.0:2020"}},
		})
	}()

	zyphron := func(args ...string) string {
		t.Helper()
		root := cli.NewRoot()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(append(args, "--server", srv.URL, "--token", ownerTok))
		if err := root.Execute(); err != nil {
			t.Fatalf("zyphron %s: %v", strings.Join(args, " "), err)
		}
		return out.String()
	}
	appURL := fmt.Sprintf("http://127.0.0.1:%d/", httpPort)
	get := func(host string) string {
		req, _ := http.NewRequest(http.MethodGet, appURL, nil)
		req.Host = host
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
		if err != nil {
			return err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	deliver := func(event string, payload map[string]any) {
		t.Helper()
		body, _ := json.Marshal(payload)
		m := hmac.New(sha256.New, secret)
		m.Write(body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/github/webhook", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-GitHub-Delivery", fmt.Sprintf("d-%d", time.Now().UnixNano()))
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(m.Sum(nil)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusAccepted {
			t.Fatalf("webhook %s: %v %v", event, err, resp)
		}
	}
	push := func(sha string) {
		deliver("push", map[string]any{"ref": "refs/heads/main", "after": sha, "deleted": false,
			"repository": map[string]any{"full_name": "acme/demo"}, "installation": map[string]any{"id": 7}})
	}
	// runFor waits for the run of commit sha and returns it once it ended.
	runFor := func(sha string, within time.Duration) db.Run {
		t.Helper()
		var run db.Run
		waitFor(t, within, "the run of "+sha[:7], func() bool {
			runs, _ := store.Runs(ctx, project, 50)
			for _, r := range runs {
				if r.SHA == sha && r.Status != "queued" && r.Status != "running" {
					run = r
					return true
				}
			}
			return false
		})
		if run.Status != "passed" {
			logs, _ := store.RunLogs(ctx, run.ID, 0)
			var b strings.Builder
			for _, c := range logs {
				fmt.Fprintf(&b, "[%s] %s", c.Step, c.Data)
			}
			t.Fatalf("run %s %s:\n%s", run.ID, run.Status, b.String())
		}
		return run
	}
	releaseOf := func(run db.Run) string {
		t.Helper()
		logs, _ := store.RunLogs(ctx, run.ID, 0)
		for _, c := range logs {
			if _, rest, ok := strings.Cut(string(c.Data), "=> release "); ok {
				return strings.Fields(rest)[0]
			}
		}
		t.Fatalf("run %s started no release", run.ID)
		return ""
	}
	eventFor := func(rel, kind string) *compile.StoredEvent {
		evs, _ := store.EventsAfter(ctx, 0, 1000)
		for _, e := range evs {
			if e.Release == rel && e.Kind == kind {
				return &e
			}
		}
		return nil
	}

	zyphron("projects", "create", project)
	pol := plan.DefaultReleasePolicy()
	pol.StepHold, pol.Watch, pol.LowTrafficWait, pol.BlueGreenHold = plan.Duration(3*time.Second), plan.Duration(3*time.Second),
		plan.Duration(3*time.Second), plan.Duration(3*time.Second)
	pol.ReadyPasses, pol.MinRequests, pol.MinSamples = 1, 20, 10
	body, _ := json.Marshal(map[string]any{"port": 8080, "health_path": "/healthz", "strategy": "canary", "policy": pol})
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/projects/"+project+"/services/web", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("set service: %v %v", err, resp)
	}
	zyphron("services", "link", project+"/web", "--repo", "acme/demo", "--branch", "main")

	t.Run("PushDeploysThroughCanary", func(t *testing.T) {
		// Push 1: tested, built, released; v1 serves.
		sha1 := repo.commit("v1", "0")
		push(sha1)
		run1 := runFor(sha1, 8*time.Minute)
		v1 := releaseOf(run1)
		waitFor(t, 2*time.Minute, "v1 serving", func() bool { return get(host) == "200 version v1" })
		waitFor(t, time.Minute, "v1 promoted", func() bool { return eventFor(v1, release.KindPromoted) != nil })
		waitFor(t, 30*time.Second, "check runs and the deployment on GitHub", func() bool {
			return len(gh.find("PATCH", "")) >= 2 && len(gh.find("POST", "/statuses")) >= 2
		})
		for _, c := range gh.find("PATCH", "") {
			if c.Body["conclusion"] != "success" {
				t.Fatalf("check run %s: %v", c.Path, c.Body)
			}
		}

		// Push 2: canary under traffic, promoted.
		l := startLoad(appURL, host)
		sha2 := repo.commit("v2", "0")
		push(sha2)
		v2 := releaseOf(runFor(sha2, 5*time.Minute))
		waitFor(t, 2*time.Minute, "v2 promoted", func() bool { return eventFor(v2, release.KindPromoted) != nil })
		counts, others := l.end()
		if counts["other"] != 0 || counts["app500"] != 0 || counts["v2"] == 0 {
			t.Fatalf("traffic during the canary of v2: %v %q", counts, others)
		}

		// Push 3: its tests pass, it fails 30% of requests: the canary rolls
		// back, an email says why, and GitHub's deployment fails with the rate.
		l = startLoad(appURL, host)
		sha3 := repo.commit("v3", "0.3")
		push(sha3)
		v3 := releaseOf(runFor(sha3, 5*time.Minute))
		waitFor(t, 2*time.Minute, "v3 rolled back", func() bool { return eventFor(v3, release.KindRolledBack) != nil })
		counts, others = l.end()
		// Zyphron's own test requests can find it before a visitor does.
		why := eventFor(v3, release.KindRolledBack).Message
		byTest := strings.Contains(why, "test requests")
		if counts["other"] != 0 || counts["app500"] == 0 && !byTest || !byTest && !strings.Contains(why, "server error") {
			t.Fatalf("traffic during the broken canary, rolled back because %q: %v %q", why, counts, others)
		}
		for i := range 10 {
			if got := get(host); got != "200 version v2" {
				t.Fatalf("request %d after the rollback: %q", i, got)
			}
		}
		waitFor(t, 30*time.Second, "the rollback on GitHub", func() bool {
			for _, c := range gh.find("POST", "/statuses") {
				if c.Body["state"] == "failure" && (strings.Contains(fmt.Sprint(c.Body["description"]), "server error") || strings.Contains(fmt.Sprint(c.Body["description"]), "test requests")) {
					return true
				}
			}
			return false
		})
		waitFor(t, 30*time.Second, "the rollback email", func() bool {
			resp, err := http.Get(mailAPI + "/api/v1/messages")
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			var list struct {
				Messages []struct{ Subject string } `json:"messages"`
			}
			return json.NewDecoder(resp.Body).Decode(&list) == nil && len(list.Messages) == 1 &&
				strings.Contains(list.Messages[0].Subject, "rolled back") && strings.Contains(list.Messages[0].Subject, v3)
		})
	})

	t.Run("PullRequestPreview", func(t *testing.T) {
		repo.git("checkout", "-q", "-b", "feature")
		sha := repo.commit("pr7", "0")
		pr := func(action string) map[string]any {
			return map[string]any{"action": action, "number": 7,
				"pull_request": map[string]any{"head": map[string]any{"sha": sha, "repo": map[string]any{"full_name": "acme/demo"}}},
				"repository":   map[string]any{"full_name": "acme/demo"}, "installation": map[string]any{"id": 7}}
		}
		deliver("pull_request", pr("opened"))
		runFor(sha, 5*time.Minute)
		previewHost := "pr-7-" + project + ".e2e.test"
		waitFor(t, 2*time.Minute, "the preview serving", func() bool { return get(previewHost) == "200 version pr7" })
		if got := get(host); got != "200 version v2" {
			t.Fatalf("production during the preview: %q", got)
		}
		waitFor(t, 30*time.Second, "the preview comment", func() bool {
			for _, c := range gh.find("POST", "/issues/7/comments") {
				if strings.Contains(fmt.Sprint(c.Body["body"]), "https://"+previewHost) {
					return true
				}
			}
			return false
		})

		// Closing the pull request removes the preview: its host is a 404.
		body, _ := json.Marshal(pr("closed"))
		m := hmac.New(sha256.New, secret)
		m.Write(body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/github/webhook", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-GitHub-Delivery", "close-7")
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(m.Sum(nil)))
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("close webhook: %v %v", err, resp)
		}
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(250 * time.Millisecond) {
			got := get(previewHost)
			if strings.HasPrefix(got, "404 ") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the preview still answers a minute after the pull request closed: %q", got)
			}
		}
		waitFor(t, 30*time.Second, "the preview's containers gone", func() bool {
			obs, _ := rt.List(ctx)
			for _, o := range obs {
				if strings.HasPrefix(o.Labels[agent.LabelService], project+"-pr7-") {
					return false
				}
			}
			return true
		})
		if got := get(host); got != "200 version v2" {
			t.Fatalf("production after the preview: %q", got)
		}
	})
}
