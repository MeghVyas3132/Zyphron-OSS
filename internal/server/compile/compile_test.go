package compile

import (
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

var base = Base{Domain: "zyphron.example", Network: "zyphron", DefaultMemoryMB: 256}

func web(stable, candidate string) Service {
	s := Service{Name: "web", Port: 8080, Env: map[string]string{"A": "1"}, MemoryMB: 512, HealthPath: "/healthz"}
	if stable != "" {
		s.Stable = &Release{ID: stable, Image: "web:" + stable}
	}
	if candidate != "" {
		s.Candidate = &Release{ID: candidate, Image: "web:" + candidate}
	}
	return s
}

func TestCompileFirstDeploy(t *testing.T) {
	p := Compile(Snapshot{Projects: []Project{{Name: "demo", Services: []Service{web("", "r1")}}}}, base)
	if err := p.Validate(); err != nil {
		t.Fatalf("compiled plan invalid: %v", err)
	}
	if len(p.Services) != 1 {
		t.Fatalf("services = %+v", p.Services)
	}
	s := p.Services[0]
	if s.ID() != "demo-web" || s.Stable != nil || s.Candidate == nil || s.Candidate.ReleaseID != "r1" {
		t.Fatalf("service = %+v", s)
	}
	c := s.Candidate.Container
	if c.Image != "web:r1" || c.Env["A"] != "1" || c.MemoryMB != 512 || !slices.Equal(c.Networks, []string{"zyphron-app-demo"}) {
		t.Fatalf("container template = %+v", c)
	}
	if s.HealthPath != "/healthz" {
		t.Fatalf("readiness probes the wrong path: %q", s.HealthPath)
	}
	if s.Release == nil || s.Release.StepHold != plan.DefaultReleasePolicy().StepHold {
		t.Fatalf("default policy not applied: %+v", s.Release)
	}
	if !slices.Equal(p.Networks, []string{"zyphron"}) {
		t.Fatalf("networks = %v", p.Networks)
	}
	if !slices.Equal(p.ProjectNetworks, []string{"zyphron-app-demo"}) {
		t.Fatalf("project networks = %v", p.ProjectNetworks)
	}
	if len(p.Routes) != 1 || p.Routes[0].Hosts[0] != "demo.zyphron.example" || p.Routes[0].HealthPath != "/healthz" ||
		p.Routes[0].Upstreams[0] != (plan.Upstream{Service: "demo-web", Port: 8080, Weight: 1}) {
		t.Fatalf("routes = %+v", p.Routes)
	}
}

func TestCompileReleaseInProgress(t *testing.T) {
	s := web("r1", "r2")
	s.Strategy = plan.StrategyCanary
	s.Action, s.ActionRevision = plan.ActionPause, 12
	s.ReleaseCommand = []string{"migrate"}
	p := Compile(Snapshot{Projects: []Project{{Name: "demo", Services: []Service{s}}}}, base)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	ps := p.Services[0]
	if ps.Stable.ReleaseID != "r1" || ps.Candidate.ReleaseID != "r2" || ps.Strategy != plan.StrategyCanary {
		t.Fatalf("service = %+v", ps)
	}
	if ps.Action != plan.ActionPause || ps.ActionRevision != 12 {
		t.Fatalf("action = %q/%d", ps.Action, ps.ActionRevision)
	}
	if !slices.Equal(ps.Candidate.ReleaseCommand, []string{"migrate"}) || ps.Stable.ReleaseCommand != nil {
		t.Fatalf("release command only belongs to the candidate: %+v / %+v", ps.Candidate, ps.Stable)
	}
}

func TestCompileHostnamesOneLabelDeep(t *testing.T) {
	api := Service{Name: "api", Port: 3000, Stable: &Release{ID: "r1", Image: "api:1"}, Domains: []string{"api.example.com"}}
	worker := Service{Name: "worker", Stable: &Release{ID: "r1", Image: "w:1"}} // no port: no route
	notDeployed := Service{Name: "docs", Port: 80}                              // no release yet: no route
	p := Compile(Snapshot{Projects: []Project{
		{Name: "demo", Services: []Service{web("r1", ""), api, worker, notDeployed}},
		{Name: "zyphron", Services: []Service{web("r1", "")}},
	}}, base)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	hosts := map[string][]string{}
	for _, r := range p.Routes {
		hosts[r.Upstreams[0].Service] = r.Hosts
	}
	want := map[string][]string{
		"demo-web":    {"demo.zyphron.example"},
		"demo-api":    {"api-demo.zyphron.example", "api.example.com"},
		"zyphron-web": {"zyphron.zyphron.example"},
	}
	if len(hosts) != len(want) {
		t.Fatalf("routes = %v", hosts)
	}
	for svc, h := range want {
		if !slices.Equal(hosts[svc], h) {
			t.Fatalf("%s hosts = %v, want %v", svc, hosts[svc], h)
		}
		for _, name := range h {
			if strings.HasSuffix(name, ".zyphron.example") && strings.Count(strings.TrimSuffix(name, ".zyphron.example"), ".") != 0 {
				t.Fatalf("%s is more than one label under the base domain", name)
			}
		}
	}
	if len(p.Services) != 4 { // docs has no release: not in the plan
		t.Fatalf("services = %d", len(p.Services))
	}
}

func TestAdmitRefusesOverMemory(t *testing.T) {
	snap := Snapshot{Projects: []Project{{Name: "demo", Services: []Service{
		{Name: "web", MemoryMB: 512, Replicas: 2, Stable: &Release{ID: "r1", Image: "w:1"}}, // 1024
		{Name: "db", Stable: &Release{ID: "r1", Image: "pg"}},                               // default 256
	}}}}
	// A new service has no old version to keep: api needs its own 300 MB.
	api := Service{Name: "api", MemoryMB: 300}
	if err := Admit(snap, "demo", api, 1580, base); err != nil {
		t.Fatalf("1580 MB should fit 1024+256+300: %v", err)
	}
	err := Admit(snap, "demo", api, 1579, base)
	if err == nil || !strings.Contains(err.Error(), "1580") || !strings.Contains(err.Error(), "1579") {
		t.Fatalf("want a refusal naming need and allocatable, got %v", err)
	}
	// Redeploying an existing service counts its running version plus the new one
	// (both run during the release).
	if err := Admit(snap, "demo", Service{Name: "web", MemoryMB: 512, Replicas: 2}, 1024+256+1024, base); err != nil {
		t.Fatalf("redeploy: %v", err)
	}
}

func TestCompileDeployStrategyOverride(t *testing.T) {
	s := web("r1", "r2")
	s.Strategy = plan.StrategyCanary
	s.Candidate.Strategy = plan.StrategyBlueGreen
	p := Compile(Snapshot{Projects: []Project{{Name: "demo", Services: []Service{s}}}}, base)
	if p.Services[0].Strategy != plan.StrategyBlueGreen {
		t.Fatalf("strategy = %q, want the deploy's blue-green", p.Services[0].Strategy)
	}
}

func TestFitsCountsRunningVersions(t *testing.T) {
	base := Base{DefaultMemoryMB: 100}
	snap := Snapshot{Projects: []Project{{Name: "demo", Services: []Service{
		{Name: "web", Replicas: 3, MemoryMB: 200, Stable: &Release{ID: "r1"}},
		{Name: "api", Stable: &Release{ID: "a1"}, Candidate: &Release{ID: "a2"}}, // 2 x 100
		{Name: "idle", Replicas: 5}, // nothing runs
	}}}}
	if err := Fits(snap, 800, base); err != nil {
		t.Fatalf("800 MB fits 600+200: %v", err)
	}
	if err := Fits(snap, 799, base); err == nil || !strings.Contains(err.Error(), "799") {
		t.Fatalf("799 MB: %v", err)
	}
}

func preview(of Service, pr int, image string) Service {
	return Service{Name: PreviewName(of.Name, pr), PreviewPR: pr, PreviewOf: of.Name, Port: of.Port, Replicas: 1,
		Strategy: plan.StrategyBlueGreen, MemoryMB: 256, Candidate: &Release{ID: fmt.Sprintf("rp%d", pr), Image: image}}
}

func TestPreviewHostOneLabelDeep(t *testing.T) {
	w := web("r1", "")
	api := Service{Name: "api", Port: 3000, Stable: &Release{ID: "r1", Image: "api:1"}}
	p := Compile(Snapshot{Projects: []Project{{Name: "shop", Services: []Service{
		w, api, preview(w, 12, "web:pr"), preview(api, 12, "api:pr"), preview(w, 7, "web:pr7"),
	}}}}, base)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	hosts := map[string][]string{}
	for _, r := range p.Routes {
		hosts[r.Upstreams[0].Service] = r.Hosts
	}
	want := map[string][]string{
		"shop-web":      {"shop.zyphron.example"},
		"shop-api":      {"api-shop.zyphron.example"},
		"shop-pr12-web": {"pr-12-shop.zyphron.example"},
		"shop-pr12-api": {"pr-12-api-shop.zyphron.example"},
		"shop-pr7-web":  {"pr-7-shop.zyphron.example"},
	}
	if len(hosts) != len(want) {
		t.Fatalf("routes = %v", hosts)
	}
	for svc, h := range want {
		if !slices.Equal(hosts[svc], h) {
			t.Fatalf("%s hosts = %v, want %v", svc, hosts[svc], h)
		}
		if strings.Count(strings.TrimSuffix(h[0], ".zyphron.example"), ".") != 0 {
			t.Fatalf("%s is more than one label under the base domain", h[0])
		}
	}
	if got := PreviewHost(Project{Name: "shop", Services: []Service{w, api}}, api, 12, base); got != "pr-12-api-shop.zyphron.example" {
		t.Fatalf("PreviewHost = %q", got)
	}
}

// Previews never change what production serves: same services, same routes.
func TestPreviewNeverTouchesProduction(t *testing.T) {
	w := web("r1", "r2")
	prod := Compile(Snapshot{Projects: []Project{{Name: "shop", Services: []Service{w}}}}, base)
	// A preview listed first (as if created earlier) still never takes the bare name.
	withPreviews := Compile(Snapshot{Projects: []Project{{Name: "shop", Services: []Service{preview(w, 3, "web:pr3"), w, preview(w, 4, "web:pr4")}}}}, base)
	var services []plan.Service
	var routes []plan.Route
	for _, s := range withPreviews.Services {
		if !strings.HasPrefix(s.Name, "pr") {
			services = append(services, s)
		}
	}
	for _, r := range withPreviews.Routes {
		preview := strings.HasPrefix(r.Upstreams[0].Service, "shop-pr")
		if r.Preview != preview {
			t.Fatalf("route %v marked preview=%v", r.Hosts, r.Preview)
		}
		if !preview {
			routes = append(routes, r)
		}
	}
	if len(services) != 1 || len(routes) != 1 || !slices.Equal(routes[0].Hosts, prod.Routes[0].Hosts) ||
		services[0].Stable.ReleaseID != "r1" || services[0].Candidate.ReleaseID != "r2" {
		t.Fatalf("production with previews: %+v %+v, without: %+v", services, routes, prod.Routes)
	}
	for _, s := range withPreviews.Services {
		if strings.HasPrefix(s.Name, "pr") && (s.Strategy != plan.StrategyBlueGreen || s.Candidate.ReleaseCommand != nil) {
			t.Fatalf("preview %+v", s)
		}
	}
}

func TestPreviewLimitEvictsOldest(t *testing.T) {
	w := web("r1", "")
	proj := Project{Name: "shop", Services: []Service{w, preview(w, 1, "a"), preview(w, 2, "b"), preview(w, 3, "c"), preview(w, 4, "d")}}
	if got := PreviewsToEvict(proj, 3); !slices.Equal(got, []string{"pr1-web"}) {
		t.Fatalf("evict %v", got)
	}
	if got := PreviewsToEvict(proj, 5); len(got) != 0 {
		t.Fatalf("evict under the limit: %v", got)
	}
	if !Reserved("pr12-web") || Reserved("prod") || Reserved("press-x") {
		t.Fatal("reserved names")
	}
}

// Without a base domain, names come from sslip.io and stay one label deep
// under the server's IP.
func TestHostQuickStartUsesSSLIP(t *testing.T) {
	quick := Base{PublicIP: netip.MustParseAddr("203.0.113.7")}
	if got := quick.Host("shop"); got != "shop.203-0-113-7.sslip.io" {
		t.Fatalf("v4: %q", got)
	}
	if got := (Base{PublicIP: netip.MustParseAddr("2001:db8::7")}).Host("shop"); got != "shop.2001-db8--7.sslip.io" {
		t.Fatalf("v6: %q", got)
	}
	if got := (Base{Domain: "zyphron.example", PublicIP: netip.MustParseAddr("203.0.113.7")}).Host("shop"); got != "shop.zyphron.example" {
		t.Fatalf("with a domain: %q", got)
	}
	proj := Project{Name: "shop", Services: []Service{{Name: "web", Port: 80, Stable: &Release{ID: "r1", Image: "web:1"}}}}
	p := Compile(Snapshot{Projects: []Project{proj}}, quick)
	if len(p.Routes) != 1 || p.Routes[0].Hosts[0] != "shop.203-0-113-7.sslip.io" {
		t.Fatalf("routes %+v", p.Routes)
	}
	if got := PreviewHost(proj, proj.Services[0], 7, quick); got != "pr-7-shop.203-0-113-7.sslip.io" {
		t.Fatalf("preview: %q", got)
	}
}

// A Cloudflare-proxied project's routes say so; others' do not.
func TestCompileMarksCloudflareRoutes(t *testing.T) {
	p := Compile(Snapshot{Projects: []Project{
		{Name: "shop", Cloudflare: true, Services: []Service{web("r1", "")}},
		{Name: "blog", Services: []Service{web("r1", "")}},
	}}, base)
	got := map[string]bool{}
	for _, r := range p.Routes {
		got[r.Hosts[0]] = r.Cloudflare
	}
	if !got["shop."+base.Domain] || got["blog."+base.Domain] {
		t.Fatalf("cloudflare flags %v", got)
	}
}

// A service that sets no limits gets its stack's: every container has memory
// and CPU limits. A service's own settings win.
func TestDefaultLimitsByStack(t *testing.T) {
	limits := func(s Service) (int, float64) {
		t.Helper()
		p := Compile(Snapshot{Projects: []Project{{Name: "demo", Services: []Service{s}}}}, base)
		c := p.Services[0].Stable.Container
		return c.MemoryMB, c.CPUs
	}
	svc := func(stack string, mem int, cpus float64) Service {
		s := web("r1", "")
		s.Stack, s.MemoryMB, s.CPUs = stack, mem, cpus
		return s
	}
	for _, c := range []struct {
		s    Service
		mem  int
		cpus float64
	}{
		{svc("nextjs", 0, 0), 512, 0.5},
		{svc("express", 0, 0), 512, 0.5},
		{svc("django", 0, 0), 512, 0.5},
		{svc("go", 0, 0), 256, 0.5},
		{svc("static", 0, 0), 256, 0.5},
		{svc("", 0, 0), base.DefaultMemoryMB, 1}, // a Dockerfile: the server's default
		{svc("nextjs", 1024, 2), 1024, 2},        // its own settings
		{svc("go", 0, 1.5), 256, 1.5},            // one of them
	} {
		if mem, cpus := limits(c.s); mem != c.mem || cpus != c.cpus {
			t.Fatalf("stack %q (%d MB, %v CPUs): got %d MB, %v CPUs; want %d, %v", c.s.Stack, c.s.MemoryMB, c.s.CPUs, mem, cpus, c.mem, c.cpus)
		}
	}
}

// The OOM rule's ceiling: the service's own, else 4x its limit, never past
// the memory the server may hand out.
func TestMaxMemoryDefault(t *testing.T) {
	s := web("r1", "") // 512 MB
	if got := MaxMemory(s, base, 0); got != 2048 {
		t.Fatalf("4x: %d", got)
	}
	if got := MaxMemory(s, base, 1500); got != 1500 {
		t.Fatalf("capped at allocatable: %d", got)
	}
	s.MaxMemoryMB = 768
	if got := MaxMemory(s, base, 1500); got != 768 {
		t.Fatalf("its own: %d", got)
	}
}

// Zyphron's own server releases blue-green only: the agent keeps the previous
// version warm and switches back if the new one cannot serve.
func TestServerProjectAlwaysBlueGreen(t *testing.T) {
	for _, bad := range []Service{
		{Name: "server", Port: 7800, Strategy: plan.StrategyCanary},
		{Name: "server", Port: 7800, Strategy: plan.StrategyRolling},
		{Name: "server", Port: 7800, ReleaseCommand: []string{"migrate"}},
		{Name: "server", Port: 7800, Replicas: 2},
	} {
		if err := CheckService(SelfProject, bad); err == nil || !strings.Contains(err.Error(), "zyphron/server") {
			t.Fatalf("%+v accepted: %v", bad, err)
		}
	}
	if err := CheckService(SelfProject, Service{Name: "server", Port: 7800, Strategy: plan.StrategyBlueGreen}); err != nil {
		t.Fatal(err)
	}
	if err := CheckService("shop", Service{Name: "server", Port: 80, Strategy: plan.StrategyCanary}); err != nil {
		t.Fatalf("another project's server: %v", err)
	}
	srv := Service{Name: "server", Port: 7800, HealthPath: "/healthz", Stable: &Release{ID: "r1", Image: "zyphron:1"}}
	p := Compile(Snapshot{Projects: []Project{{Name: SelfProject, Services: []Service{srv}}}}, base)
	if len(p.Services) != 1 || !p.Services[0].SelfDeploy || p.Services[0].EffectiveStrategy() != plan.StrategyBlueGreen {
		t.Fatalf("service %+v", p.Services)
	}
	if hosts := p.Routes[0].Hosts; !slices.Contains(hosts, "zyphron.example") || !slices.Contains(hosts, "zyphron.zyphron.example") {
		t.Fatalf("hosts %v", hosts)
	}
}

// In a container the server reaches Postgres, the registry and BuildKit on
// their own networks and sockets, and listens for Caddy on the app network.
func TestServerProjectRunsInContainerMode(t *testing.T) {
	srv := Service{Name: "server", Port: 7800, Stable: &Release{ID: "r1", Image: "zyphron:1"}}
	p := Compile(Snapshot{Projects: []Project{{Name: SelfProject, Services: []Service{srv}}}}, base)
	c := p.Services[0].Stable.Container
	args := strings.Join(c.Command, " ")
	for _, want := range []string{"--listen 0.0.0.0:7800", "--db-password-file /etc/zyphron/secrets/postgres-password",
		"--registry http://zyphron-registry:5000"} {
		if !strings.Contains(args, want) {
			t.Fatalf("command %q lacks %q", args, want)
		}
	}
	if c.Env["ZYPHRON_SELF_RELEASE"] != "r1" {
		t.Fatalf("release stamp env %v", c.Env)
	}
	// The database is env, so a release can be pointed elsewhere (ZYPHRON_DB).
	if strings.Contains(args, "--db ") || c.Env["ZYPHRON_DB"] != "postgres://zyphron@zyphron-postgres:5432/zyphron?sslmode=disable" {
		t.Fatalf("command %q, env %v", args, c.Env)
	}
	srvDB := srv
	srvDB.Env = map[string]string{"ZYPHRON_DB": "postgres://elsewhere/zyphron"}
	if c := Compile(Snapshot{Projects: []Project{{Name: SelfProject, Services: []Service{srvDB}}}}, base).Services[0].Stable.Container; c.Env["ZYPHRON_DB"] != "postgres://elsewhere/zyphron" {
		t.Fatalf("service env not kept: %v", c.Env)
	}
	// An install (or a test) can put the host side elsewhere.
	alt := base
	alt.Self = SelfHost{ConfigDir: "/tmp/zy/etc", SourcesDir: "/tmp/zy/src", BuildKitDir: "/tmp/zy/bk", Networks: []string{"db-x"},
		DB: "postgres://zyphron@pg-x:5432/zyphron?sslmode=disable"}
	ac := Compile(Snapshot{Projects: []Project{{Name: SelfProject, Services: []Service{srv}}}}, alt).Services[0].Stable.Container
	if !slices.Equal(ac.Networks, []string{"zyphron", "db-x"}) || ac.Env["ZYPHRON_DB"] != alt.Self.DB ||
		ac.Volumes[0].Source != "/tmp/zy/etc" || ac.Volumes[0].Target != "/etc/zyphron" {
		t.Fatalf("custom host side: %+v", ac)
	}
	if !slices.Equal(c.Networks, []string{"zyphron", "zyphron-db", "zyphron-build"}) {
		t.Fatalf("networks %v", c.Networks)
	}
	mounts := map[string]bool{}
	for _, m := range c.Volumes {
		mounts[m.Source+":"+m.Target+":"+fmt.Sprint(m.ReadOnly)] = true
	}
	for _, want := range []string{"/etc/zyphron:/etc/zyphron:true", "/var/lib/zyphron/sources:/var/lib/zyphron/sources:false",
		"/run/zyphron/buildkit:/run/zyphron/buildkit:false"} {
		if !mounts[want] {
			t.Fatalf("mounts %v lack %s", mounts, want)
		}
	}
	// Another project's service named server is an ordinary app.
	other := Compile(Snapshot{Projects: []Project{{Name: "shop", Services: []Service{srv}}}}, base)
	if oc := other.Services[0].Stable.Container; len(oc.Volumes) != 0 || len(oc.Command) != 0 {
		t.Fatalf("an app got the server's container: %+v", oc)
	}
}

// Generated hosts can coincide across projects: service api of project x is
// api-x, and so is project api-x. The first keeps the host; the clash is
// reported so the API can refuse the change that makes it.
func TestHostClashes(t *testing.T) {
	api := web("r1", "")
	api.Name = "api"
	snap := Snapshot{Projects: []Project{
		{Name: "x", Services: []Service{web("r1", ""), api}},
		{Name: "api-x", Services: []Service{web("r1", "")}},
	}}
	p := Compile(snap, base)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	owners := map[string][]string{}
	for _, r := range p.Routes {
		for _, h := range r.Hosts {
			owners[h] = append(owners[h], r.Upstreams[0].Service)
		}
	}
	if got := owners["api-x.zyphron.example"]; len(got) != 1 || got[0] != "x-api" {
		t.Fatalf("api-x.zyphron.example routed to %v", got)
	}
	c := HostClashes(snap, base)
	if len(c) != 1 || c[0].Host != "api-x.zyphron.example" || c[0].Kept != "x-api" || c[0].Dropped != "api-x-web" {
		t.Fatalf("clashes %+v", c)
	}
}

// Names that look like a preview host (pr-<n>...) would take a pull
// request's preview: kept for previews.
func TestPreviewHostNamesReserved(t *testing.T) {
	for _, n := range []string{"pr-3", "pr-3-shop", "pr-12-api"} {
		if !ReservedHost(n) {
			t.Errorf("%s not reserved", n)
		}
	}
	for _, n := range []string{"pr", "prod", "pr-x", "press-3", "api-pr-3"} {
		if ReservedHost(n) {
			t.Errorf("%s reserved", n)
		}
	}
}

// Adopted containers join the app network (so Caddy and services reach them)
// and keep everything else they were adopted with.
func TestCompileAdopted(t *testing.T) {
	spec := &plan.AdoptedSpec{ImageID: "sha256:pg16"}
	snap := Snapshot{Projects: []Project{{Name: "shop", Adopted: []plan.Adopted{
		{Name: "legacy-db-1", ID: "abc", ComposeProject: "legacy", ComposeService: "db", MemoryMB: 512, Restart: "unless-stopped", Spec: spec}}}}}
	p := Compile(snap, base)
	want := []plan.Adopted{{Name: "legacy-db-1", Project: "shop", ID: "abc", ComposeProject: "legacy", ComposeService: "db",
		Networks: []string{"zyphron-app-shop"}, MemoryMB: 512, Restart: "unless-stopped", Spec: spec}}
	if !reflect.DeepEqual(p.Adopted, want) {
		t.Fatalf("adopted %+v", p.Adopted)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

// A service's volumes and command reach each version's container.
func TestCompileVolumesAndCommand(t *testing.T) {
	vols := []plan.Mount{{Source: "monitoring_grafana-data", Target: "/var/lib/grafana"}}
	snap := Snapshot{Projects: []Project{{Name: "mon", Services: []Service{{Name: "grafana", Port: 3000, Replicas: 1,
		Volumes: vols, Command: []string{"grafana", "server"}, Networks: []string{"monitoring_default"},
		Cron:   []plan.CronJob{{Name: "backup", Schedule: "@daily", Command: []string{"grafana", "backup"}}},
		Stable: &Release{ID: "r1", Image: "grafana/grafana:11"}}}}}}
	p := Compile(snap, base)
	c := p.Services[0].Stable.Container
	if !reflect.DeepEqual(c.Volumes, vols) || !reflect.DeepEqual(c.Command, []string{"grafana", "server"}) ||
		!reflect.DeepEqual(c.Networks, []string{"zyphron-app-mon", "monitoring_default"}) {
		t.Fatalf("container %+v", c)
	}
	if len(p.Services[0].Cron) != 1 || p.Services[0].Cron[0].Name != "backup" {
		t.Fatalf("cron %+v", p.Services[0].Cron)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

// Projects do not share a network, and a preview (code of an open pull
// request) shares none with production, adopted databases included.
func TestCompileIsolatesProjectsAndPreviews(t *testing.T) {
	preview := Service{Name: "pr7-web", PreviewPR: 7, PreviewOf: "web", Port: 8080, Networks: []string{"legacy_default", "project:blog"},
		Stable: &Release{ID: "r9", Image: "web:pr7"}}
	linked := web("r1", "")
	linked.Networks = []string{"legacy_default", "project:blog"}
	p := Compile(Snapshot{Projects: []Project{
		{Name: "shop", Services: []Service{linked, preview}, Adopted: []plan.Adopted{{Name: "shop-db"}}},
		{Name: "blog", Services: []Service{web("r2", "")}},
		{Name: "empty"},
		{Name: "dbs", Adopted: []plan.Adopted{{Name: "minio"}}},
		{Name: SelfProject, Services: []Service{{Name: SelfService, Port: 7800, Stable: &Release{ID: "r3", Image: "z"}}}},
	}}, base)
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, s := range p.Services {
		got[s.ID()] = s.Stable.Container.Networks
	}
	for _, a := range p.Adopted {
		got[a.Name] = a.Networks
	}
	want := map[string][]string{
		"shop-web":       {"zyphron-app-shop", "legacy_default", "zyphron-app-blog"},
		"shop-pr7-web":   {"zyphron-preview-shop"},
		"shop-db":        {"zyphron-app-shop"},
		"blog-web":       {"zyphron-app-blog"},
		"minio":          {"zyphron-app-dbs"},
		"zyphron-server": {"zyphron", "zyphron-db", "zyphron-build"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("networks\n got %v\nwant %v", got, want)
	}
	if w := []string{"zyphron-app-shop", "zyphron-preview-shop", "zyphron-app-blog", "zyphron-app-dbs"}; !slices.Equal(p.ProjectNetworks, w) {
		t.Fatalf("project networks %v, want %v", p.ProjectNetworks, w)
	}
	if !slices.Equal(p.Networks, []string{"zyphron"}) {
		t.Fatalf("networks %v", p.Networks)
	}
}

func TestCheckLinks(t *testing.T) {
	snap := Snapshot{Projects: []Project{{Name: "shop"}, {Name: "blog"}}}
	if err := CheckLinks(snap, Service{Networks: []string{"legacy_default", "project:blog"}}); err != nil {
		t.Fatal(err)
	}
	if err := CheckLinks(snap, Service{Networks: []string{"project:nope"}}); err == nil {
		t.Fatal("a link to an unknown project was accepted")
	}
}

// Header rules and redirects are the production site's: a preview gets none
// (a redirect to the live site would make it untestable).
func TestCompileHTTPRules(t *testing.T) {
	s := web("shop/web:1", "")
	s.HTTP = &plan.HTTPRules{ResponseHeaders: map[string]string{"X-Frame-Options": "DENY"}}
	pr := preview(s, 7, "shop/web:pr7")
	pr.HTTP = s.HTTP
	p := Compile(Snapshot{Projects: []Project{{Name: "shop", Services: []Service{s, pr}}}}, Base{Domain: "example.com", Network: "zyphron"})
	if len(p.Routes) != 2 {
		t.Fatalf("routes %+v", p.Routes)
	}
	for _, r := range p.Routes {
		if live := !strings.HasPrefix(r.Hosts[0], "pr-"); live != (r.HTTP != nil) {
			t.Errorf("%v: http rules %+v", r.Hosts, r.HTTP)
		}
	}
	s.HTTP = &plan.HTTPRules{RequestHeaders: map[string]string{"bad name": "x"}}
	if err := CheckService("shop", s); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad rule: %v", err)
	}
}

// Deploying an older service, or giving a worker a port, never takes the
// project's address away from the live website.
func TestBareNameStaysWithTheLiveService(t *testing.T) {
	r := func(id string) *Release { return &Release{ID: id, Image: "x:" + id} }
	base := Base{Domain: "zyphron.example"}
	for name, c := range map[string]struct {
		main string
		api  Service // the older one
		want string
	}{
		"first deploy of an older service": {"web", Service{Name: "api", Port: 80, Candidate: r("a1")}, "shop-web"},
		"both live":                        {"web", Service{Name: "api", Port: 80, Stable: r("a1")}, "shop-web"},
		"both live, the older had it":      {"api", Service{Name: "api", Port: 80, Stable: r("a1")}, "shop-api"},
		"nobody recorded who has it":       {"", Service{Name: "api", Port: 80, Candidate: r("a1")}, "shop-web"},
		"who had it is a worker now":       {"api", Service{Name: "api", Stable: r("a1")}, "shop-web"},
	} {
		proj := Project{Name: "shop", Main: c.main, Services: []Service{c.api, {Name: "web", Port: 80, Stable: r("w1")}}}
		p := Compile(Snapshot{Projects: []Project{proj}}, base)
		got := ""
		for _, rt := range p.Routes {
			if slices.Contains(rt.Hosts, "shop.zyphron.example") {
				got += rt.Upstreams[0].Service
			}
		}
		if got != c.want {
			t.Errorf("%s: the project's address goes to %q, want %q", name, got, c.want)
		}
		if h := PreviewHost(proj, Service{Name: "web"}, 7, base); (h == "pr-7-shop.zyphron.example") != (c.want == "shop-web") {
			t.Errorf("%s: preview at %s", name, h)
		}
	}
}
