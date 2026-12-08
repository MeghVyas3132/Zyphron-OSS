//go:build integration

package e2e

import (
	"bytes"
	"context"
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
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cli"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// buildFlaky builds the test app image tag with VERSION and FAIL_RATE baked in.
func buildFlaky(t *testing.T, tag, version, failRate string) {
	t.Helper()
	dir := t.TempDir()
	arch, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker arch: %v", err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "flaky"), "./testdata/flaky")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build flaky: %v\n%s", err, out)
	}
	df, _ := os.ReadFile("testdata/flaky/Dockerfile")
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), df, 0o600)
	if out, err := exec.Command("docker", "build", "-q", "-t", tag, "--build-arg", "VERSION="+version,
		"--build-arg", "FAIL_RATE="+failRate, dir).CombinedOutput(); err != nil {
		t.Fatalf("docker build %s: %v\n%s", tag, err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", tag).Run() })
}

// load sends 50 requests a second to host and sorts the answers.
type load struct {
	mu     sync.Mutex
	counts map[string]int // "v1", "v2", ..., "app500", "other"
	others []string
	stop   chan struct{}
	done   chan struct{}
}

func startLoad(url, host string) *load {
	l := &load{counts: map[string]int{}, stop: make(chan struct{}), done: make(chan struct{})}
	client := &http.Client{Timeout: 5 * time.Second}
	go func() {
		defer close(l.done)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		var wg sync.WaitGroup
		for {
			select {
			case <-l.stop:
				wg.Wait()
				return
			case <-tick.C:
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, _ := http.NewRequest(http.MethodGet, url, nil)
				req.Host = host
				resp, err := client.Do(req)
				var key, detail string
				if err != nil {
					key, detail = "other", err.Error()
				} else {
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					body := strings.TrimSpace(string(b))
					switch {
					case resp.StatusCode == 200 && strings.HasPrefix(body, "version "):
						key = strings.TrimPrefix(body, "version ")
					case resp.StatusCode == 500 && strings.HasPrefix(body, "flaky failure"):
						key = "app500"
					default:
						key, detail = "other", fmt.Sprintf("%d %q", resp.StatusCode, body)
					}
				}
				l.mu.Lock()
				l.counts[key]++
				if detail != "" && len(l.others) < 10 {
					l.others = append(l.others, detail)
				}
				l.mu.Unlock()
			}()
		}
	}()
	return l
}

func (l *load) end() (map[string]int, []string) {
	close(l.stop)
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts, l.others
}

func TestE2EReleases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = scope(t) // this test's agent leaves other tests' containers alone
	suffix := time.Now().Format("150405")
	project := "e2e" + suffix
	host := project + ".e2e.test"
	img := func(v string) string { return "zy-e2e-flaky:" + v + "-" + suffix }
	buildFlaky(t, img("v1"), "v1", "0")
	buildFlaky(t, img("v2"), "v2", "0")
	buildFlaky(t, img("v3"), "v3", "0.3")
	t.Cleanup(func() {
		obs, _ := rt.List(context.Background())
		for _, o := range obs {
			if strings.HasPrefix(o.Labels[agent.LabelService], project+"-") {
				_ = rt.Remove(context.Background(), o.ID)
			}
		}
	})

	// Server: Postgres, API, email through Mailpit.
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
	notifier := &notify.Notifier{Mailer: &notify.SMTP{URL: "smtp://" + smtpAddr}, From: "Zyphron <ops@zyphron.test>",
		To: []string{"owner@example.com"}, Kinds: []string{release.KindRolledBack, release.KindFailed, "incident.*"},
		Feed: store, Timeline: store.ReleaseTimeline}
	go notifier.Run(ctx)
	netName := "zyphron-e2e-rel-" + suffix
	srv := httptest.NewServer(api.NewWith(api.Config{Store: store, Model: store, Notifier: notifier,
		Base: compile.Base{Domain: "e2e.test", Network: netName, DefaultMemoryMB: 64}}))
	defer srv.Close()

	// Edge: Caddy writing its access log where the agent reads it.
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), netName) })
	logDir := t.TempDir()
	adminPort, httpPort, probePort := testutil.FreePort(t), testutil.FreePort(t), testutil.FreePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}`
	caddy := plan.Container{Service: "caddy", Name: "zy-e2e-rel-caddy-" + suffix, Image: "caddy:2.11-alpine", Networks: []string{netName},
		Command: []string{"sh", "-c", "echo '" + boot + "' > /tmp/b.json && caddy run --config /tmp/b.json"},
		Volumes: []plan.Mount{{Source: logDir, Target: "/logs"}},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: httpPort, Container: 80},
			{HostIP: "127.0.0.1", Host: probePort, Container: 2020}}}
	if err := rt.Pull(ctx, caddy.Image); err != nil {
		t.Fatal(err)
	}
	cid, err := rt.Create(ctx, caddy, map[string]string{"art.zyphron.test": "e2e"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Remove(context.Background(), cid) })
	if err := rt.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}
	admin := proxy.Client{Admin: "http://" + origin}
	waitFor(t, 30*time.Second, "caddy admin", func() bool { _, err := admin.Current(ctx); return err == nil })

	// Agent.
	agentCtx, stopAgent := context.WithCancel(ctx)
	agentDone := make(chan struct{})
	defer func() { stopAgent(); <-agentDone }()
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx, agent.Config{
			ServerURL: srv.URL, Token: agentTok, StatePath: filepath.Join(t.TempDir(), "plan.json"),
			Interval: 2 * time.Second, LongPoll: 5 * time.Second, RetryMin: 200 * time.Millisecond, RetryMax: time.Second,
			Runtime: rt, Jobs: rt, Probe: proxy.Prober{Addr: fmt.Sprintf("http://127.0.0.1:%d", probePort)}, AccessLog: filepath.Join(logDir, "access.log"), ReleaseTick: 500 * time.Millisecond,
			Reconcile: agent.Options{HealthTimeout: 30 * time.Second, PollEvery: 200 * time.Millisecond, StopTimeout: 5 * time.Second},
			Proxy: proxy.Applier{Client: admin, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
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
	get := func() string {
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
	events := func() []compile.StoredEvent {
		evs, err := store.EventsAfter(ctx, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}
	eventFor := func(rel, kind string) *compile.StoredEvent {
		for _, e := range events() {
			if e.Release == rel && e.Kind == kind {
				return &e
			}
		}
		return nil
	}

	zyphron("projects", "create", project)
	// Test timings; the thresholds are the spec's defaults.
	pol := plan.DefaultReleasePolicy()
	pol.StepHold, pol.Watch, pol.LowTrafficWait, pol.BlueGreenHold = plan.Duration(3*time.Second), plan.Duration(3*time.Second),
		plan.Duration(3*time.Second), plan.Duration(3*time.Second)
	pol.ReadyPasses, pol.MinRequests, pol.MinSamples = 1, 20, 10
	body, _ := json.Marshal(map[string]any{"port": 8080, "health_path": "/healthz", "policy": pol})
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/projects/"+project+"/services/web", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("set service: %v %v", err, resp)
	}
	target := project + "/web"

	v1 := strings.Fields(zyphron("deploy", target, "--image", img("v1")))[1]
	waitFor(t, 90*time.Second, "v1 serving", func() bool { return get() == "200 version v1" })
	// The server counts v1 as in progress until the agent's promoted event
	// arrives; a deploy before that is refused with 409, as it should be.
	waitFor(t, 30*time.Second, "v1 promoted on the server", func() bool { return eventFor(v1, release.KindPromoted) != nil })

	var v2 string
	t.Run("CanaryPromotes", func(t *testing.T) {
		l := startLoad(appURL, host)
		out := zyphron("deploy", target, "--image", img("v2"), "--strategy", "canary")
		v2 = strings.Fields(out)[1] // "release <id> of ..."
		waitFor(t, 2*time.Minute, "v2 promoted", func() bool { return eventFor(v2, release.KindPromoted) != nil })
		waitFor(t, 10*time.Second, "v2 serving everything", func() bool {
			for range 10 {
				if get() != "200 version v2" {
					return false
				}
			}
			return true
		})
		counts, others := l.end()
		var weights []float64
		for _, e := range events() {
			if e.Release == v2 && e.Kind == release.KindStep {
				weights = append(weights, e.Numbers["weight"])
			}
		}
		if fmt.Sprint(weights) != "[5 25 50 100]" {
			t.Fatalf("canary weights %v, want [5 25 50 100]", weights)
		}
		if counts["other"] != 0 || counts["app500"] != 0 {
			t.Fatalf("failed requests during the canary: %v %q", counts, others)
		}
		if counts["v1"] == 0 || counts["v2"] == 0 {
			t.Fatalf("traffic was not shared during the canary: %v", counts)
		}
		t.Logf("canary traffic: %v", counts)
	})

	t.Run("BrokenCanaryRollsBackAndEmails", func(t *testing.T) {
		if v2 == "" {
			t.Skip("needs the promoted v2")
		}
		l := startLoad(appURL, host)
		out := zyphron("deploy", target, "--image", img("v3"), "--strategy", "canary")
		v3 := strings.Fields(out)[1]
		waitFor(t, 2*time.Minute, "v3 rolled back", func() bool { return eventFor(v3, release.KindRolledBack) != nil })
		// The agent applied stable's weight before it reported the rollback.
		for i := range 20 {
			if got := get(); got != "200 version v2" {
				t.Fatalf("request %d after the rollback: %q, want v2", i, got)
			}
		}
		counts, others := l.end()
		if counts["other"] != 0 {
			t.Fatalf("requests failed outside the app during the broken canary: %v %q", counts, others)
		}
		if counts["app500"] == 0 {
			t.Fatalf("the broken canary never served an error: %v", counts)
		}
		t.Logf("broken canary traffic: %v; reason: %s", counts, eventFor(v3, release.KindRolledBack).Message)

		var list struct {
			Total    int `json:"total"`
			Messages []struct {
				ID      string `json:"ID"`
				Subject string `json:"Subject"`
			} `json:"messages"`
		}
		waitFor(t, 30*time.Second, "the rollback email", func() bool {
			resp, err := http.Get(mailAPI + "/api/v1/messages")
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			return json.NewDecoder(resp.Body).Decode(&list) == nil && len(list.Messages) > 0
		})
		time.Sleep(time.Second)
		resp, _ := http.Get(mailAPI + "/api/v1/messages")
		_ = json.NewDecoder(resp.Body).Decode(&list)
		_ = resp.Body.Close()
		if len(list.Messages) != 1 || !strings.Contains(list.Messages[0].Subject, "rolled back") || !strings.Contains(list.Messages[0].Subject, v3) {
			t.Fatalf("inbox: %+v", list.Messages)
		}
		mresp, err := http.Get(mailAPI + "/api/v1/message/" + list.Messages[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		var msg struct{ Text string }
		_ = json.NewDecoder(mresp.Body).Decode(&msg)
		_ = mresp.Body.Close()
		for _, s := range []string{"candidate_error_rate", "candidate 5xx", "1.0%"} {
			if !strings.Contains(msg.Text, s) {
				t.Fatalf("email lacks %q:\n%s", s, msg.Text)
			}
		}
		if out := zyphron("releases", target); !strings.Contains(out, v3) || !strings.Contains(out, "rolled_back") {
			t.Fatalf("releases:\n%s", out)
		}
	})
}
