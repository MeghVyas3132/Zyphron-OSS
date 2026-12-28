//go:build integration

package api

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/secret"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

func TestMonitoring(t *testing.T) {
	e := newEnv(t, 4096)
	key := filepath.Join(t.TempDir(), "master.key")
	if _, err := secret.Generate(key); err != nil {
		t.Fatal(err)
	}
	box, err := secret.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	e.h, _ = NewServer(Config{Store: e.d, Model: e.d, Ops: e.d, Adopted: e.d, Monitoring: NewMonitoringStore(e.d, box),
		Base: compile.Base{Domain: "zyphron.test", Network: "zyphron", DefaultMemoryMB: 256}})
	e.setup()
	room := func(free uint64) {
		t.Helper()
		st := plan.Status{ObservedAt: time.Now().UTC(), Host: &plan.HostReading{MemoryTotal: 4 << 30, MemoryAvailable: free,
			Disks: []plan.DiskReading{{Path: "/", Total: 40 << 30, Free: 20 << 30}}}}
		if err := e.d.RecordAgentStatus(t.Context(), st); err != nil {
			t.Fatal(err)
		}
	}
	latest := func() plan.Plan {
		t.Helper()
		p, err := e.d.LatestPlan(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	e.call("PUT", "/v1/monitoring", `{"on":true}`, http.StatusConflict) // nothing known of the room
	room(1 << 30)
	e.call("PUT", "/v1/monitoring", `{"on":true}`, http.StatusConflict)
	room(3 << 30)
	e.call("PUT", "/v1/monitoring", `{"on":true,"keep_days":400}`, http.StatusUnprocessableEntity)
	if latest().Monitoring != nil {
		t.Fatal("on after a refusal")
	}
	if got := e.call("PUT", "/v1/monitoring", `{"on":true,"keep_days":7}`, http.StatusOK); got["url"] != "https://grafana.zyphron.test" || got["state"] != "starting" {
		t.Fatal(got)
	}
	p := latest()
	if p.Monitoring == nil || *p.Monitoring != (plan.Monitoring{Host: "grafana.zyphron.test", Network: "zyphron", KeepDays: 7}) {
		t.Fatalf("%+v", p.Monitoring)
	}
	pw, _ := e.call("GET", "/v1/monitoring/password", "", http.StatusOK)["password"].(string)
	if len(pw) < 20 {
		t.Fatalf("password %q", pw)
	}
	if got := do(t, e.h, "GET", "/v1/monitoring", e.owner, "").Body.String(); strings.Contains(got, pw) {
		t.Fatal("the password is in the status")
	}
	if code := do(t, e.h, "GET", "/v1/agent/monitoring", e.owner, "").Code; code == http.StatusOK {
		t.Fatal("an owner token reads the agent's")
	}
	e.call("POST", "/v1/projects", `{"name":"grafana"}`, http.StatusConflict)

	e.call("PUT", "/v1/monitoring", `{"on":false}`, http.StatusOK)
	if latest().Monitoring != nil {
		t.Fatal("still on")
	}
	e.call("PUT", "/v1/monitoring", `{"on":true}`, http.StatusOK)
	if again := e.call("GET", "/v1/monitoring/password", "", http.StatusOK)["password"]; again != pw {
		t.Fatal("Grafana would refuse the new password")
	}
}

func TestTellApps(t *testing.T) {
	v := func(env map[string]string) *plan.Version { return &plan.Version{Container: plan.Container{Env: env}} }
	s := []plan.Service{{Project: "shop", Name: "web", Stable: v(nil)}, {Project: "shop", Name: "own", Stable: v(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://elsewhere.example"})},
		{Project: "zyphron", Name: "server", SelfDeploy: true, Stable: v(nil)}}
	tellApps(s)
	if env := s[0].Stable.Container.Env; env["OTEL_EXPORTER_OTLP_ENDPOINT"] != otlpEndpoint || env["OTEL_SERVICE_NAME"] != "shop-web" {
		t.Fatal(env)
	}
	if env := s[1].Stable.Container.Env; len(env) != 1 {
		t.Fatal("changed an app's own", env)
	}
	if s[2].Stable.Container.Env != nil {
		t.Fatal("told Zyphron's own server")
	}
}
