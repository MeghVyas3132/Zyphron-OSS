//go:build integration

// Package e2e runs the server, agent, Postgres, Caddy and Docker together.
package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

func waitFor(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func TestE2EPlanToContainers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = scope(t) // this test's agent leaves other tests' containers alone
	suffix := time.Now().Format("150405")
	service := "e2e-whoami-" + suffix
	t.Cleanup(func() {
		obs, _ := rt.List(context.Background())
		for _, o := range obs {
			if o.Labels[agent.LabelService] == service {
				_ = rt.Remove(context.Background(), o.ID)
			}
		}
	})

	// Server: Postgres + API.
	url, _ := testutil.StartPostgres(t)
	store, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	ownerTok, _ := store.CreateToken(ctx, db.KindOwner)
	agentTok, _ := store.CreateToken(ctx, db.KindAgent)
	srv := httptest.NewServer(api.New(store, nil))
	serverUp := true
	defer func() {
		if serverUp {
			srv.Close()
		}
	}()

	// Edge: Caddy on a shared network.
	netName := "zyphron-e2e-" + suffix
	if err := rt.EnsureNetwork(ctx, netName); err != nil {
		t.Fatal(err)
	}
	dropNetwork(t, rt, netName)
	adminPort, httpPort := testutil.FreePort(t), testutil.FreePort(t)
	origin := fmt.Sprintf("127.0.0.1:%d", adminPort)
	boot := `{"admin":{"listen":"0.0.0.0:2019","origins":["` + origin + `"]}}`
	caddy := plan.Container{Service: "caddy", Name: "zy-e2e-caddy-" + suffix, Image: "caddy:2.11-alpine", Networks: []string{netName},
		Command: []string{"sh", "-c", "echo '" + boot + "' > /tmp/b.json && caddy run --config /tmp/b.json"},
		Ports:   []plan.Port{{HostIP: "127.0.0.1", Host: adminPort, Container: 2019}, {HostIP: "127.0.0.1", Host: httpPort, Container: 80}}}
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
	defer stopAgent()
	go func() {
		_ = agent.Run(agentCtx, agent.Config{
			ServerURL: srv.URL, Token: agentTok, StatePath: filepath.Join(t.TempDir(), "plan.json"),
			Interval: 2 * time.Second, LongPoll: 5 * time.Second, RetryMin: 200 * time.Millisecond, RetryMax: time.Second,
			Runtime: rt, Reconcile: agent.Options{HealthTimeout: 30 * time.Second, PollEvery: 200 * time.Millisecond, StopTimeout: 5 * time.Second},
			Proxy: proxy.Applier{Client: admin, UpstreamAddr: func(s string, p int) string { return fmt.Sprintf("%s:%d", s, p) },
				Options: proxy.Options{AdminListen: "0.0.0.0:2019", AdminOrigins: []string{origin}, HTTPPort: 80, AccessLog: true}},
		})
	}()

	// Owner stores a plan.
	body := fmt.Sprintf(`{"networks":["%[1]s"],"containers":[{"service":"%[2]s","name":"zy-%[2]s","image":"traefik/whoami:v1.10",
	  "networks":["%[1]s"],"env":{"WHOAMI_NAME":"e2e"}}],
	  "routes":[{"hosts":["e2e.test"],"upstreams":[{"service":"%[2]s","port":80,"weight":100}]}]}`, netName, service)
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/v1/plan", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ownerTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("put plan: %v %v", err, resp)
	}
	_ = resp.Body.Close()

	reachable := func() bool {
		r, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/", httpPort), nil)
		r.Host = "e2e.test"
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode == 200 && strings.Contains(string(b), "Name: e2e")
	}
	waitFor(t, 60*time.Second, "app reachable through Caddy", reachable)

	// Server goes away; someone deletes the app container.
	srv.Close()
	serverUp = false
	managedID := func() string {
		obs, _ := rt.List(ctx)
		for _, o := range obs {
			if o.Labels[agent.LabelService] == service && o.Running {
				return o.ID
			}
		}
		return ""
	}
	old := managedID()
	if old == "" {
		t.Fatal("no managed container found")
	}
	if err := rt.Remove(ctx, old); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 30*time.Second, "agent to recreate the container with the server down", func() bool {
		id := managedID()
		return id != "" && id != old
	})
	waitFor(t, 30*time.Second, "app reachable again", reachable)
}

// scope names a test's containers apart from every other test's on the shared
// Docker (runtime.LabelScope), so its agent does not remove theirs.
// dropNetwork removes network at the end of the test, after every container
// of the test's scope: a network with containers attached cannot be removed,
// and the containers' own cleanups, registered earlier, run later (LIFO).
func dropNetwork(t *testing.T, rt *runtime.Docker, network string) {
	t.Cleanup(func() {
		ctx := context.Background()
		if rt.Scope != "" {
			obs, _ := rt.List(ctx)
			for _, o := range obs {
				_ = rt.Remove(ctx, o.ID)
			}
		}
		names := []string{network}
		if rt.Scope != "" { // the projects' networks its agent made
			names, _ = rt.ManagedNetworks(ctx)
		}
		for _, n := range names {
			if err := rt.RemoveNetwork(ctx, n); err != nil {
				t.Logf("leaving network %s: %v", n, err)
			}
		}
	})
}

func scope(t *testing.T) string {
	return fmt.Sprintf("e2e-%s-%d", t.Name(), time.Now().UnixNano())
}
