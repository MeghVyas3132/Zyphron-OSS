//go:build integration

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cli"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/web"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

// An app's whole life, once through the dashboard's forms and once through
// the command line, against real Docker, Caddy and Postgres: create, set up,
// deploy, break and be healed, delete.
func TestE2EOperate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = scope(t)
	suffix := time.Now().Format("150405")
	dash, term := "dash"+suffix, "term"+suffix // the project of each half
	image := "zy-e2e-flaky:op-" + suffix
	buildFlaky(t, image, "v1", "0")
	volume := "zy-e2e-data-" + suffix
	t.Cleanup(func() {
		obs, _ := rt.List(context.Background())
		for _, o := range obs {
			if s := o.Labels[agent.LabelService]; strings.HasPrefix(s, dash+"-") || strings.HasPrefix(s, term+"-") {
				_ = rt.Remove(context.Background(), o.ID)
			}
		}
		_ = exec.Command("docker", "volume", "rm", "-f", volume).Run()
	})

	// Server: the API and the dashboard on one address, as `zyphron server` has them.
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
	netName := "zyphron-e2e-op-" + suffix
	base := compile.Base{Domain: "e2e.test", Network: netName, DefaultMemoryMB: 64}
	apiH := api.NewWith(api.Config{Store: store, Model: store, Domains: store, Adopted: store, Ops: store, Base: base})
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	site := "http://localhost:" + u.Port()
	if handler, err = web.New(web.Config{DB: store, API: apiH, Base: base, URL: site}); err != nil {
		t.Fatal(err)
	}

	// Edge.
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	dropNetwork(t, rt, netName)
	logDir := t.TempDir()
	adminPort, httpPort, probePort := testutil.FreePort(t), testutil.FreePort(t), testutil.FreePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	edge := "zy-e2e-op-caddy-" + suffix
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}`
	caddy := plan.Container{Service: "caddy", Name: edge, Image: "caddy:2.11-alpine", Networks: []string{netName},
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

	// Agent, with a caretaker that does not wait as long as in production.
	stateDir := t.TempDir()
	agentCtx, stopAgent := context.WithCancel(ctx)
	agentDone := make(chan struct{})
	defer func() { stopAgent(); <-agentDone }()
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx, agent.Config{Edge: edge,
			ServerURL: srv.URL, Token: agentTok, StatePath: filepath.Join(stateDir, "plan.json"),
			Interval: 2 * time.Second, LongPoll: 5 * time.Second, RetryMin: 200 * time.Millisecond, RetryMax: time.Second,
			Runtime: rt, Jobs: rt, Probe: proxy.Prober{Addr: fmt.Sprintf("http://127.0.0.1:%d", probePort)}, AccessLog: filepath.Join(logDir, "access.log"), ReleaseTick: 500 * time.Millisecond,
			Reconcile: agent.Options{HealthTimeout: 30 * time.Second, PollEvery: 200 * time.Millisecond, StopTimeout: 5 * time.Second},
			Care:      &agent.Caretaker{Every: 500 * time.Millisecond, Hold: 3 * time.Second, Grace: 8 * time.Second, Settle: 2 * time.Second},
			Proxy: &proxy.Applier{Client: admin, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
				Options: proxy.Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80,
					AccessLog: true, AccessLogFile: "/logs/access.log", ProbeListen: "0.0.0.0:2020"}},
		})
	}()

	visit := func(project, path string) (string, http.Header) {
		req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", httpPort, path), nil)
		req.Host = project + ".e2e.test"
		c := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		if err != nil {
			return err.Error(), http.Header{}
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return fmt.Sprintf("%d %s", resp.StatusCode, strings.TrimSpace(string(b))), resp.Header
	}
	answers := func(project string) func() bool {
		return func() bool { got, _ := visit(project, "/"); return got == "200 version v1" }
	}
	happened := func(service, kind string) func() bool {
		return func() bool {
			evs, err := store.EventsAfter(ctx, 0, 1000)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range evs {
				if e.Service == service && e.Kind == kind {
					return true
				}
			}
			return false
		}
	}
	containers := func(service string) int {
		obs, err := rt.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, o := range obs {
			if o.Labels[agent.LabelService] == service {
				n++
			}
		}
		return n
	}

	// ---- through the dashboard ----

	key := db.Passkey{ID: []byte("e2e"), Name: "Test", Credential: []byte("{}")}
	if err := store.AddPasskey(ctx, key, ""); err != nil {
		t.Fatal(err)
	}
	cookie, err := store.OpenSession(ctx, key.ID, key.Credential)
	if err != nil {
		t.Fatal(err)
	}
	page := func(method, path string, form url.Values, want int) string {
		t.Helper()
		req, _ := http.NewRequest(method, site+path, strings.NewReader(form.Encode()))
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: "zyphron", Value: cookie})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d (want %d) %s %s", method, path, resp.StatusCode, want, resp.Header.Get("HX-Trigger"), b)
		}
		return string(b)
	}
	proj, web1 := "/app/projects/"+dash, "/app/projects/"+dash+"/services/web"
	const done = http.StatusNoContent
	page("POST", "/app/projects", url.Values{"name": {dash}}, done)
	page("POST", proj+"/services", url.Values{"name": {"web"}, "port": {"8080"}, "health_path": {"/healthz"}}, done)
	page("POST", web1+"/container", url.Values{"command": {`--say "hello there"`}, "volumes": {volume}}, http.StatusBadRequest)
	page("POST", web1+"/container", url.Values{"command": {`--say "hello there"`}, "volumes": {volume + ":/data\n"}}, done)
	page("POST", web1+"/http", url.Values{"response_headers": {"X-From: zyphron"}, "redirects": {"/old/* /new/* 301"}}, done)
	page("POST", web1+"/deploy", url.Values{"image": {image}}, done)
	waitFor(t, time.Minute, "the app through Caddy", answers(dash))
	waitFor(t, time.Minute, "the release to be promoted", happened(dash+"-web", "release.promoted"))
	if got, _ := visit(dash, "/args"); got != `200 ["--say" "hello there"]` {
		t.Errorf("start command: %s", got)
	}
	if _, h := visit(dash, "/"); h.Get("X-From") != "zyphron" {
		t.Errorf("response header: %v", h)
	}
	if got, h := visit(dash, "/old/x"); !strings.HasPrefix(got, "301") || h.Get("Location") != "/new/x" {
		t.Errorf("redirect: %s %v", got, h)
	}
	if b := page("GET", proj+"/web?tab=settings", nil, http.StatusOK); !strings.Contains(b, volume+":/data") || !strings.Contains(b, "hello there") {
		t.Error("the service page does not show what was saved")
	}

	// It hangs; the caretaker restarts it and the incident closes by itself.
	visit(dash, "/break")
	waitFor(t, time.Minute, "a restart", happened(dash+"-web", agent.KindCareRestarted))
	waitFor(t, time.Minute, "the app to answer again", answers(dash))
	waitFor(t, time.Minute, "the incident to close", happened(dash+"-web", agent.KindServiceDown+".resolved"))
	if b := page("GET", "/app/incidents", nil, http.StatusOK); !strings.Contains(b, "Copy restarted") || !strings.Contains(b, "No open incidents") {
		t.Error("the incidents page does not tell the story")
	}

	// ---- through the command line ----

	run := func(stdin string, args ...string) (string, error) {
		root := cli.NewRoot()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetIn(strings.NewReader(stdin))
		root.SetArgs(append(args, "--server", srv.URL, "--token", ownerTok))
		err := root.Execute()
		return out.String(), err
	}
	zyphron := func(args ...string) string {
		t.Helper()
		out, err := run("", args...)
		if err != nil {
			t.Fatalf("zyphron %s: %v", strings.Join(args, " "), err)
		}
		return out
	}
	target := term + "/web"
	zyphron("projects", "create", term)
	zyphron("services", "set", target, "--port", "8080", "--health-path", "/healthz", "--heal=false", "--volume", volume+":/data",
		"--command", `--say 'two words'`, "--response-header", "X-From: cli")
	zyphron("deploy", target, "--image", image)
	waitFor(t, time.Minute, "the second app", answers(term))
	waitFor(t, time.Minute, "its release to be promoted", happened(term+"-web", "release.promoted"))
	if got, _ := visit(term, "/args"); got != `200 ["--say" "two words"]` {
		t.Errorf("start command: %s", got)
	}
	if out := zyphron("status"); !strings.Contains(out, "Everything is running") || !strings.Contains(out, target) {
		t.Errorf("status:\n%s", out)
	}
	visit(term, "/break") // with healing off it is reported and left alone
	waitFor(t, time.Minute, "the incident", happened(term+"-web", agent.KindServiceDown))
	time.Sleep(5 * time.Second)
	if happened(term+"-web", agent.KindCareRestarted)() {
		t.Error("a service with healing off was restarted")
	}
	if out := zyphron("status"); !strings.Contains(out, "Something needs you") || !strings.Contains(out, term+"-web is down") {
		t.Errorf("status:\n%s", out)
	}
	if out := zyphron("incidents", "--timeline"); !strings.Contains(out, "open for") || !strings.Contains(out, agent.KindCareRestarted) {
		t.Errorf("incidents:\n%s", out)
	}
	if out := zyphron("report"); !strings.Contains(out, "2 promoted") || !strings.Contains(out, "1 restarts") {
		t.Errorf("report:\n%s", out)
	}
	if !answers(dash)() {
		t.Error("the other project does not answer")
	}

	// ---- deletion ----

	if _, err := rt.RemoveImage(ctx, image); err == nil {
		t.Fatal("Docker removed an image in use")
	}
	if _, err := run("no\n", "services", "delete", target); err == nil {
		t.Fatal("deleted without the name")
	}
	out, err := run(target+"\n", "services", "delete", target)
	if err != nil || !strings.Contains(out, volume) {
		t.Fatalf("services delete: %v\n%s", err, out)
	}
	waitFor(t, time.Minute, "its containers to go", func() bool { return containers(term+"-web") == 0 })
	waitFor(t, 30*time.Second, "its address to stop answering", func() bool {
		got, _ := visit(term, "/")
		return !strings.HasPrefix(got, "503 broken") && !answers(term)()
	})
	if out := zyphron("status"); !strings.Contains(out, "Everything is running") || strings.Contains(out, target) {
		t.Errorf("status after deletion:\n%s", out)
	}
	zyphron("projects", "delete", term, "--yes")
	if _, err := run("", "projects", "delete", term, "--yes"); err == nil {
		t.Error("deleted twice")
	}
	if !answers(dash)() {
		t.Error("deleting one project broke the other")
	}

	page("POST", proj+"/delete", url.Values{"confirm": {"wrong"}}, http.StatusBadRequest)
	page("POST", proj+"/delete", url.Values{"confirm": {dash}}, done)
	page("GET", proj, nil, http.StatusNotFound)
	waitFor(t, time.Minute, "its containers to go", func() bool { return containers(dash+"-web") == 0 })
	waitFor(t, 30*time.Second, "its release state to go", func() bool {
		_, err := os.Stat(filepath.Join(stateDir, "releases", dash+"-web.json"))
		return os.IsNotExist(err)
	})
	if ok, err := rt.HasVolume(ctx, volume); err != nil || !ok {
		t.Errorf("the volume is gone (%v)", err)
	}
	if _, err := rt.RemoveImage(ctx, image); err != nil {
		t.Errorf("remove an unused image: %v", err)
	}
}
