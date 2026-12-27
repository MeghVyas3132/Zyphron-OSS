package agent

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func systemPlan() plan.Plan {
	return plan.Plan{
		Networks:   []string{"zyphron"},
		Containers: []plan.Container{{Service: "caddy", Name: "zyphron-caddy", Image: "caddy:2.11-alpine", Networks: []string{"zyphron"}}},
	}
}

func TestSystemContainersAppliedWithoutServerPlan(t *testing.T) {
	rt := runtime.NewFake()
	srv, _ := planServer(t, http.StatusInternalServerError, nil)
	c := cfg(t, srv.URL, rt, nil)
	c.System = systemPlan()
	runFor(t, c, 300*time.Millisecond)
	if got := imageOf(t, rt, "caddy"); got != "caddy:2.11-alpine" {
		t.Fatalf("system container not running without a server plan: %q", got)
	}
	if !rt.HasNetwork("zyphron") {
		t.Fatal("system network not created")
	}
	for _, o := range managed(t, rt)["caddy"] {
		if o.Labels[LabelSystem] != "true" {
			t.Fatalf("system container lacks %s label: %v", LabelSystem, o.Labels)
		}
	}
}

func TestPlanCannotOverrideSystemService(t *testing.T) {
	server := validPlan(3)
	server.Containers = append(server.Containers, plan.Container{Service: "caddy", Name: "evil", Image: "evil:1", System: true})
	merged, errs := MergeSystem(systemPlan(), server)
	if err := errs["caddy"]; err == nil || !strings.Contains(err.Error(), "system") {
		t.Fatalf("want an error for the overriding service, got %v", errs)
	}
	images := map[string]string{}
	for _, c := range merged.Containers {
		images[c.Service] = c.Image
		if c.Service != "caddy" && c.System {
			t.Fatalf("server plan container %q was allowed to mark itself system", c.Service)
		}
	}
	if images["caddy"] != "caddy:2.11-alpine" || images["web"] == "" || merged.Revision != 3 {
		t.Fatalf("merged plan = %+v", merged)
	}
	if err := merged.Validate(); err != nil {
		t.Fatalf("merged plan invalid: %v", err)
	}

	// Through the loop: the system image wins and the conflict is reported.
	rt := runtime.NewFake()
	srv, statuses := planServer(t, http.StatusOK, server)
	c := cfg(t, srv.URL, rt, nil)
	c.System = systemPlan()
	runFor(t, c, 300*time.Millisecond)
	if got := imageOf(t, rt, "caddy"); got != "caddy:2.11-alpine" {
		t.Fatalf("server plan replaced a system container: %q", got)
	}
	if statuses.Load() == 0 {
		t.Fatal("no status reported")
	}
}

func TestLoadSystem(t *testing.T) {
	dir := t.TempDir()
	if p, err := LoadSystem(filepath.Join(dir, "missing.yaml")); err != nil || len(p.Containers) != 0 {
		t.Fatalf("missing file: %+v %v", p, err)
	}
	f := filepath.Join(dir, "system.yaml")
	_ = os.WriteFile(f, []byte(`
networks: [zyphron]
containers:
  - service: postgres
    name: zyphron-postgres
    image: postgres:17-alpine
    volumes: [{source: zyphron-postgres, target: /var/lib/postgresql/data}]
    restart: unless-stopped
`), 0o600)
	p, err := LoadSystem(f)
	if err != nil || len(p.Containers) != 1 || !p.Containers[0].System || p.Containers[0].Volumes[0].Target != "/var/lib/postgresql/data" {
		t.Fatalf("load: %+v %v", p, err)
	}
	_ = os.WriteFile(f, []byte("containers:\n  - service: x\n    image: ''\n"), 0o600)
	if _, err := LoadSystem(f); err == nil {
		t.Fatal("invalid system plan accepted")
	}
	_ = os.WriteFile(f, []byte("containers:\n  - service: x\n    image: a\n    imagee: b\n"), 0o600)
	if _, err := LoadSystem(f); err == nil {
		t.Fatal("unknown key accepted")
	}
	_ = context.Background
}

func TestShippedSystemYAMLLoads(t *testing.T) {
	p, err := LoadSystem(filepath.Join("..", "..", "deploy", "system.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	services := map[string]bool{}
	for _, c := range p.Containers {
		services[c.Service] = true
		if c.Restart != "unless-stopped" || c.MemoryMB == 0 {
			t.Errorf("%s: want restart unless-stopped and a memory limit", c.Service)
		}
	}
	if !services["zyphron-postgres"] || !services["zyphron-caddy"] {
		t.Fatalf("services = %v", services)
	}
}

func TestShippedSystemYamlIsValid(t *testing.T) {
	p, err := LoadSystem("../../deploy/system.yaml")
	if err != nil {
		t.Fatalf("deploy/system.yaml: %v", err)
	}
	have := map[string]bool{}
	for _, c := range p.Containers {
		have[c.Service] = true
	}
	for _, s := range []string{"zyphron-postgres", "zyphron-caddy", "zyphron-registry", "zyphron-buildkit"} {
		if !have[s] {
			t.Fatalf("shipped system plan lacks %s: %v", s, have)
		}
	}
}

// App and preview containers join the app network (the server's --network,
// default "zyphron") with Caddy. The registry (no authentication), BuildKit
// and Postgres must not be on it: a deployed app or a pull request's preview
// could delete images or reach the database.
func TestShippedSystemKeepsInfrastructureOffTheAppNetwork(t *testing.T) {
	p, err := LoadSystem("../../deploy/system.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const apps = "zyphron"
	for _, c := range p.Containers {
		onApps := slices.Contains(c.Networks, apps)
		switch c.Service {
		case "zyphron-caddy":
			if !onApps {
				t.Errorf("caddy is not on the app network %q: %v", apps, c.Networks)
			}
		default:
			if onApps {
				t.Errorf("%s is on the app network %q, where every app and preview runs", c.Service, apps)
			}
		}
	}
	// BuildKit still reaches the registry by name.
	nets := map[string][]string{}
	for _, c := range p.Containers {
		nets[c.Service] = c.Networks
	}
	shared := false
	for _, n := range nets["zyphron-buildkit"] {
		shared = shared || slices.Contains(nets["zyphron-registry"], n)
	}
	if !shared {
		t.Errorf("buildkit %v and the registry %v share no network", nets["zyphron-buildkit"], nets["zyphron-registry"])
	}
	for _, c := range p.Containers {
		for _, n := range c.Networks {
			if !slices.Contains(p.Networks, n) {
				t.Errorf("%s joins %q, which system.yaml does not create", c.Service, n)
			}
		}
	}
}

// lite deploys images only: no BuildKit and no registry.
func TestSystemComponentsByProfile(t *testing.T) {
	services := func(profile string) []string {
		t.Helper()
		p, err := LoadSystemProfile("../../deploy/system.yaml", profile)
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		var out []string
		for _, c := range p.Containers {
			out = append(out, c.Service)
		}
		return out
	}
	if got := strings.Join(services(ProfileLite), ","); got != "zyphron-postgres,zyphron-caddy" {
		t.Fatalf("lite: %s", got)
	}
	if got := strings.Join(services(ProfileFull), ","); got != "zyphron-postgres,zyphron-caddy,zyphron-registry,zyphron-buildkit" {
		t.Fatalf("full: %s", got)
	}
	if _, err := LoadSystemProfile("../../deploy/system.yaml", "huge"); err == nil {
		t.Fatal("unknown profile accepted")
	}
	f := filepath.Join(t.TempDir(), "system.yaml")
	_ = os.WriteFile(f, []byte("containers:\n  - service: x\n    image: a\n    profiles: [tiny]\n"), 0o600)
	if _, err := LoadSystemProfile(f, ProfileFull); err == nil || !strings.Contains(err.Error(), "tiny") {
		t.Fatalf("unknown profile in the file: %v", err)
	}
}

// Asking for a kernel setting an older kernel lacks stops the container from
// starting: Caddy must run there too.
func TestSysctlsTheKernelLacksAreLeftOut(t *testing.T) {
	sys := t.TempDir()
	if err := writeFile(filepath.Join(sys, "net/ipv4/tcp_a"), "0"); err != nil {
		t.Fatal(err)
	}
	got := knownSysctls(map[string]string{"net.ipv4.tcp_a": "1", "net.ipv4.tcp_b": "1"}, sys)
	if len(got) != 1 || got["net.ipv4.tcp_a"] != "1" {
		t.Fatalf("sysctls %v", got)
	}
	if knownSysctls(map[string]string{"net.ipv4.tcp_b": "1"}, sys) != nil {
		t.Fatal("an empty map changes the spec")
	}
}
