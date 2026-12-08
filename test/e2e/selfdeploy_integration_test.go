//go:build integration

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cli"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// buildServerImage builds Zyphron for the Docker host's architecture and
// tags it for each of tags.
func buildServerImage(t *testing.T, tags ...string) {
	t.Helper()
	dir := t.TempDir()
	arch, err := exec.Command("docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatalf("docker arch: %v", err)
	}
	build := exec.Command("go", "build", "-trimpath", "-o", filepath.Join(dir, "zyphron"), "../../cmd/zyphron")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build zyphron: %v\n%s", err, out)
	}
	df, _ := os.ReadFile("testdata/server/Dockerfile")
	_ = os.WriteFile(filepath.Join(dir, "Dockerfile"), df, 0o600)
	args := []string{"build", "-q"}
	for _, tag := range tags {
		args = append(args, "-t", tag)
	}
	if out, err := exec.Command("docker", append(args, dir)...).CombinedOutput(); err != nil {
		t.Fatalf("docker build: %v\n%s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", append([]string{"rmi", "-f"}, tags...)...).Run() })
}

// probeLoad GETs url 50 times a second and counts the answers that are not 200.
type probeLoad struct {
	mu      sync.Mutex
	ok, bad int
	details []string
	stop    chan struct{}
	done    chan struct{}
}

func startProbeLoad(url string) *probeLoad {
	l := &probeLoad{stop: make(chan struct{}), done: make(chan struct{})}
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
				resp, err := client.Get(url)
				detail := ""
				if err != nil {
					detail = err.Error()
				} else {
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						detail = fmt.Sprintf("%d %s", resp.StatusCode, bytes.TrimSpace(b))
					}
				}
				l.mu.Lock()
				defer l.mu.Unlock()
				if detail == "" {
					l.ok++
					return
				}
				l.bad++
				if len(l.details) < 10 {
					l.details = append(l.details, detail)
				}
			}()
		}
	}()
	return l
}

func (l *probeLoad) end() (ok, bad int, details []string) {
	close(l.stop)
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ok, l.bad, l.details
}

// Zyphron releases its own server: v1 is deployed by a server on the host,
// which then hands over (as docs/INSTALL.md describes); v2 is released by v1
// blue-green with zero failed requests and the agent follows it; v3 cannot
// reach its database, so the keeper keeps v2 serving, and the email names the
// database error.
func TestE2ESelfDeploy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = scope(t)
	suffix := time.Now().Format("150405")
	img := func(v string) string { return "zy-e2e-server:" + v + "-" + suffix }
	buildServerImage(t, img("v1"), img("v2"), img("v3"))
	t.Cleanup(func() {
		obs, _ := rt.List(context.Background())
		for _, o := range obs {
			if o.Labels[agent.LabelService] == "zyphron-server" {
				_ = rt.Remove(context.Background(), o.ID)
			}
		}
	})

	// The host side an install has in /etc/zyphron: the Postgres password and
	// the master key, read by the server container (root) through a mount.
	etc := t.TempDir()
	_ = os.Chmod(etc, 0o755) //nolint:gosec // the container reads it
	pwb := make([]byte, 16)
	_, _ = rand.Read(pwb)
	password := hex.EncodeToString(pwb)
	_ = os.MkdirAll(filepath.Join(etc, "secrets"), 0o755)                                                             //nolint:gosec // the container reads it
	if err := os.WriteFile(filepath.Join(etc, "secrets", "postgres-password"), []byte(password), 0o644); err != nil { //nolint:gosec // test secret
		t.Fatal(err)
	}
	keyPath := filepath.Join(etc, "secrets", "master.key")
	if _, err := secret.Generate(keyPath); err != nil {
		t.Fatal(err)
	}

	appNet, dbNet := "zy-e2e-self-"+suffix, "zy-e2e-self-db-"+suffix
	for _, n := range []string{appNet, dbNet} {
		if err := rt.EnsureNetwork(ctx, n); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.RemoveNetwork(context.Background(), n) })
	}
	start := func(c plan.Container) {
		t.Helper()
		if err := rt.Pull(ctx, c.Image); err != nil {
			t.Fatal(err)
		}
		id, err := rt.Create(ctx, c, map[string]string{"art.zyphron.test": "e2e-self"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
		if err := rt.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	// Postgres on the database network (and the host's loopback for the host server).
	pg, pgPort := "zy-e2e-self-pg-"+suffix, testutil.FreePort(t)
	start(plan.Container{Service: "pg", Name: pg, Image: "postgres:17-alpine", Networks: []string{dbNet},
		Env:   map[string]string{"POSTGRES_USER": "zyphron", "POSTGRES_DB": "zyphron", "POSTGRES_PASSWORD": password},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: pgPort, Container: 5432}}})
	var store *db.DB
	waitFor(t, time.Minute, "postgres", func() bool {
		d, err := db.Open(ctx, fmt.Sprintf("postgres://zyphron:%s@127.0.0.1:%d/zyphron?sslmode=disable", password, pgPort))
		if err != nil {
			return false
		}
		if err := d.Migrate(ctx); err != nil {
			d.Close()
			return false
		}
		store = d
		return true
	})
	defer store.Close()
	box, err := secret.Load(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	store.UseSealer(box)
	ownerTok, _ := store.CreateToken(ctx, db.KindOwner)
	agentTok, _ := store.CreateToken(ctx, db.KindAgent)

	// Mailpit on the app network, where the server container sends email.
	mail, mailAPIPort := "zy-e2e-self-mail-"+suffix, testutil.FreePort(t)
	start(plan.Container{Service: "mail", Name: mail, Image: "axllent/mailpit:v1.27", Networks: []string{appNet},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: mailAPIPort, Container: 8025}}})
	mailAPI := fmt.Sprintf("http://127.0.0.1:%d", mailAPIPort)

	// Caddy: the server's route also on the internal listener (7800) the agent uses.
	logDir := t.TempDir()
	adminPort, probePort, internalPort := testutil.FreePort(t), testutil.FreePort(t), testutil.FreePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}`
	start(plan.Container{Service: "caddy", Name: "zy-e2e-self-caddy-" + suffix, Image: "caddy:2.11-alpine", Networks: []string{appNet},
		Command: []string{"sh", "-c", "echo '" + boot + "' > /tmp/b.json && caddy run --config /tmp/b.json"},
		Volumes: []plan.Mount{{Source: logDir, Target: "/logs"}},
		Ports: []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: probePort, Container: 2020},
			{HostIP: "127.0.0.1", Host: internalPort, Container: 7800}}})
	admin := proxy.Client{Admin: "http://" + origin}
	waitFor(t, 30*time.Second, "caddy admin", func() bool { _, err := admin.Current(ctx); return err == nil })
	internal := fmt.Sprintf("http://127.0.0.1:%d", internalPort)

	self := compile.SelfHost{ConfigDir: etc, SourcesDir: t.TempDir(), BuildKitDir: t.TempDir(), Networks: []string{dbNet},
		DB: "postgres://zyphron@" + pg + ":5432/zyphron?sslmode=disable"}
	base := compile.Base{Domain: "e2e.test", Network: appNet, DefaultMemoryMB: 64, Self: self}
	hostSrv := httptest.NewServer(api.NewWith(api.Config{Store: store, Model: store, Base: base}))
	defer hostSrv.Close()

	stateDir := t.TempDir()
	runAgent := func(serverURL string) (stop func()) {
		agentCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = agent.Run(agentCtx, agent.Config{
				ServerURL: serverURL, Token: agentTok, StatePath: filepath.Join(stateDir, "plan.json"),
				Interval: 2 * time.Second, LongPoll: 5 * time.Second, RetryMin: 200 * time.Millisecond, RetryMax: time.Second,
				Runtime: rt, Probe: proxy.Prober{Addr: fmt.Sprintf("http://127.0.0.1:%d", probePort)},
				AccessLog: filepath.Join(logDir, "access.log"), ReleaseTick: 500 * time.Millisecond,
				Reconcile: agent.Options{HealthTimeout: 30 * time.Second, PollEvery: 200 * time.Millisecond, StopTimeout: 5 * time.Second},
				Proxy: proxy.Applier{Client: admin, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
					Options: proxy.Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80,
						InternalListen: ":7800", AccessLog: true, AccessLogFile: "/logs/access.log", ProbeListen: "0.0.0.0:2020"}},
			})
		}()
		return func() { cancel(); <-done }
	}
	zyphron := func(server string, args ...string) string {
		t.Helper()
		root := cli.NewRoot()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(append(args, "--server", server, "--token", ownerTok))
		if err := root.Execute(); err != nil {
			t.Fatalf("zyphron %s: %v", strings.Join(args, " "), err)
		}
		return out.String()
	}
	released := func(server, id, status string) bool {
		out := zyphron(server, "releases", "zyphron/server")
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, id) && strings.Contains(line, status) {
				return true
			}
		}
		return false
	}
	env := []string{"ZYPHRON_DOMAIN=e2e.test", "ZYPHRON_NETWORK=" + appNet, "ZYPHRON_PROFILE=lite",
		"ZYPHRON_SELF_CONFIG_DIR=" + self.ConfigDir, "ZYPHRON_SELF_SOURCES_DIR=" + self.SourcesDir,
		"ZYPHRON_SELF_BUILDKIT_DIR=" + self.BuildKitDir, "ZYPHRON_SELF_NETWORKS=" + dbNet, "ZYPHRON_SELF_DB=" + self.DB,
		"ZYPHRON_SMTP_URL=smtp://" + mail + ":1025", "ZYPHRON_MAIL_FROM=Zyphron <ops@zyphron.test>", "ZYPHRON_MAIL_TO=owner@example.com"}
	setService := func(server string, extra ...string) {
		t.Helper()
		args := []string{"services", "set", "zyphron/server", "--port", "7800", "--health-path", "/healthz", "--memory", "256"}
		for _, kv := range append(append([]string(nil), env...), extra...) {
			args = append(args, "--env", kv)
		}
		zyphron(server, args...)
	}

	// v1, released by the server on the host.
	stopAgent := runAgent(hostSrv.URL)
	zyphron(hostSrv.URL, "projects", "create", "zyphron")
	setService(hostSrv.URL)
	pol := plan.DefaultReleasePolicy()
	pol.Watch, pol.BlueGreenHold, pol.ReadyPasses = plan.Duration(5*time.Second), plan.Duration(10*time.Second), 1
	body, _ := json.Marshal(map[string]any{"policy": pol})
	req, _ := http.NewRequest(http.MethodPut, hostSrv.URL+"/v1/projects/zyphron/services/server", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("set policy: %v %v", err, resp)
	}
	v1 := strings.Fields(zyphron(hostSrv.URL, "deploy", "zyphron/server", "--image", img("v1")))[1]
	waitFor(t, 2*time.Minute, "v1 promoted and answering on the internal listener", func() bool {
		resp, err := http.Get(internal + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK && released(hostSrv.URL, v1, "promoted")
	})

	// The handover: the host server stops; the agent talks to whichever server
	// version Caddy's internal listener sends it to.
	stopAgent()
	hostSrv.Close()
	stopAgent = runAgent(internal)
	defer func() { stopAgent() }()

	// v2, released by v1, under load: not one failed request, and the agent follows.
	load := startProbeLoad(internal + "/healthz")
	v2 := strings.Fields(zyphron(internal, "deploy", "zyphron/server", "--image", img("v2")))[1]
	waitFor(t, 3*time.Minute, "v2 promoted (the agent's events delivered through v2)", func() bool {
		return released(internal, v2, "promoted")
	})
	ok, bad, details := load.end()
	if bad != 0 || ok < 100 {
		t.Fatalf("during the v2 release: %d ok, %d failed: %v", ok, bad, details)
	}

	// v3 cannot reach its database: v2 serves throughout, the keeper fails v3.
	setService(internal, "ZYPHRON_DB=postgres://zyphron@nowhere.invalid:5432/zyphron?sslmode=disable")
	load = startProbeLoad(internal + "/healthz")
	v3 := strings.Fields(zyphron(internal, "deploy", "zyphron/server", "--image", img("v3")))[1]
	began := time.Now()
	waitFor(t, 3*time.Minute, "the keeper to fail v3", func() bool { return released(internal, v3, "failed") })
	if took := time.Since(began); took > 2*time.Minute {
		t.Fatalf("the keeper took %s", took)
	}
	time.Sleep(3 * time.Second) // keep the load on past the failure
	ok, bad, details = load.end()
	if bad != 0 || ok < 100 {
		t.Fatalf("during the broken v3: %d ok, %d failed: %v", ok, bad, details)
	}

	// The email says why: the database v3 could not reach.
	var text string
	waitFor(t, time.Minute, "the failure email", func() bool {
		resp, err := http.Get(mailAPI + "/api/v1/search?query=" + v3)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		var list struct {
			Messages []struct{ ID string } `json:"messages"`
		}
		if json.NewDecoder(resp.Body).Decode(&list) != nil || len(list.Messages) == 0 {
			return false
		}
		mresp, err := http.Get(mailAPI + "/api/v1/message/" + list.Messages[0].ID)
		if err != nil {
			return false
		}
		defer func() { _ = mresp.Body.Close() }()
		var msg struct{ Text string }
		_ = json.NewDecoder(mresp.Body).Decode(&msg)
		text = msg.Text
		return true
	})
	if !strings.Contains(text, "nowhere.invalid") || !strings.Contains(text, "keeper") {
		t.Fatalf("email does not name the database error:\n%s", text)
	}
}
