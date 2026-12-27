//go:build integration

package e2e

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cli"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

type okProber struct{}

func (okProber) Probe(context.Context, string, string) (int, error) { return 200, nil }

// A running Compose project moves in: its web container becomes a service
// running the same image next to it, on the old network (so it still finds
// the database as "db"); its database is adopted, connected to the app
// network, recorded, and never restarted.
func TestImportComposeProject(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	rt, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	rt.Scope = scope(t)
	suffix := time.Now().Format("150405")
	legacy, appNet, legacyNet := "legacy"+suffix, "zyphron-e2e-imp-"+suffix, "zy-e2e-legacy-"+suffix
	for _, n := range []string{legacyNet, appNet} {
		if err := rt.EnsureNetwork(ctx, n); err != nil {
			t.Fatal(err)
		}
		dropNetwork(t, rt, n)
	}
	for _, img := range []string{"postgres:17-alpine", "nginx:1.29-alpine"} {
		if err := rt.Pull(ctx, img); err != nil {
			t.Fatal(err)
		}
	}
	labels := func(svc string) map[string]string {
		return map[string]string{"com.docker.compose.project": legacy, "com.docker.compose.service": svc}
	}
	start := func(c plan.Container, svc string) string {
		id, err := rt.Create(ctx, c, labels(svc))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Remove(context.Background(), id) })
		if err := rt.Start(ctx, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	dbName := legacy + "-db-1"
	dbID := start(plan.Container{Service: "db", Name: dbName, Image: "postgres:17-alpine", Restart: "unless-stopped",
		Env: map[string]string{"POSTGRES_HOST_AUTH_METHOD": "trust"}}, "db")
	// Compose gives each container its service name as an alias on the project network.
	if out, err := exec.Command("docker", "network", "connect", "--alias", "db", legacyNet, dbName).CombinedOutput(); err != nil {
		t.Fatalf("alias: %v %s", err, out)
	}
	start(plan.Container{Service: "web", Name: legacy + "-web-1", Image: "nginx:1.29-alpine", Networks: []string{legacyNet},
		Env: map[string]string{"APP_DB": "postgres://db:5432/app"}}, "web")
	dbBefore, err := rt.Inspect(ctx, dbID)
	if err != nil {
		t.Fatal(err)
	}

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
	srv := httptest.NewServer(api.NewWith(api.Config{Store: store, Model: store, Adopted: store,
		Base: compile.Base{Domain: "e2e.test", Network: appNet, DefaultMemoryMB: 64}}))
	defer srv.Close()

	agentCtx, stopAgent := context.WithCancel(ctx)
	agentDone := make(chan struct{})
	defer func() { stopAgent(); <-agentDone }()
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx, agent.Config{ServerURL: srv.URL, Token: agentTok, StatePath: filepath.Join(t.TempDir(), "plan.json"),
			Interval: time.Second, LongPoll: 3 * time.Second, RetryMin: 200 * time.Millisecond, RetryMax: time.Second,
			Runtime: rt, Jobs: rt, Probe: okProber{}, ReleaseTick: 500 * time.Millisecond,
			Reconcile: agent.Options{HealthTimeout: 30 * time.Second, PollEvery: 200 * time.Millisecond, StopTimeout: 5 * time.Second}})
	}()

	root := cli.NewRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	restore := cli.SetComposeSource(rt) // the test's containers carry its scope
	defer restore()
	root.SetArgs([]string{"import", "compose", legacy, "--into", "shop", "--apply", "--server", srv.URL, "--token", ownerTok})
	if err := root.Execute(); err != nil {
		t.Fatalf("import: %v\n%s", err, out.String())
	}
	t.Log(out.String())

	// The web service runs the same image next to the old container, on the old network.
	var newWeb string
	waitFor(t, 90*time.Second, "the imported web service running", func() bool {
		obs, _ := rt.List(ctx)
		for _, o := range obs {
			if o.Labels[agent.LabelService] == "shop-web" && o.Running {
				newWeb = o.Name
				return true
			}
		}
		return false
	})
	if out, err := exec.Command("docker", "exec", newWeb, "getent", "hosts", "db").CombinedOutput(); err != nil {
		t.Fatalf("the moved service does not find its database as db: %v %s", err, out)
	}
	if out, err := exec.Command("docker", "exec", newWeb, "printenv", "APP_DB").CombinedOutput(); err != nil ||
		strings.TrimSpace(string(out)) != "postgres://db:5432/app" {
		t.Fatalf("env not carried over: %v %s", err, out)
	}

	// The database: on its project's network, its spec recorded, never restarted.
	waitFor(t, 60*time.Second, "the adopted database recorded", func() bool {
		list, _ := store.ListAdopted(ctx, "shop")
		return len(list) == 1 && list[0].Spec != nil && list[0].ID == dbID && list[0].ComposeService == "db"
	})
	dbAfter, err := rt.Inspect(ctx, dbID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(dbAfter.Networks, appNet+"-app-shop") || !dbAfter.Started.Equal(dbBefore.Started) || !dbAfter.Running {
		t.Fatalf("adopted database %+v (was started %v)", dbAfter, dbBefore.Started)
	}
}
