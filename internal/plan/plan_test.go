package plan

import (
	"strings"
	"testing"
)

func minimal() Plan {
	return Plan{
		Revision: 1,
		Containers: []Container{{
			Service: "web", Name: "web", Image: "traefik/whoami:v1.10",
			Env: map[string]string{"A": "1"},
		}},
		Routes: []Route{{
			Hosts:     []string{"app.example.com"},
			Upstreams: []Upstream{{Service: "web", Port: 80, Weight: 100}},
		}},
	}
}

func TestValidateAcceptsMinimal(t *testing.T) {
	if err := minimal().Validate(); err != nil {
		t.Fatalf("minimal plan rejected: %v", err)
	}
}

func TestValidateAcceptsVolumes(t *testing.T) {
	p := minimal()
	p.Containers[0].Volumes = []Mount{{Source: "zyphron-pg_data.1", Target: "/var/lib/postgresql/data"},
		{Source: "/etc/zyphron", Target: "/etc/zyphron", ReadOnly: true}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]struct {
		mutate  func(*Plan)
		wantErr string
	}{
		"duplicate service": {func(p *Plan) {
			p.Containers = append(p.Containers, Container{Service: "web", Name: "web2", Image: "x"})
		}, "duplicate service"},
		"empty image":         {func(p *Plan) { p.Containers[0].Image = "" }, "image"},
		"unknown upstream":    {func(p *Plan) { p.Routes[0].Upstreams[0].Service = "nope" }, "unknown service"},
		"all weights zero":    {func(p *Plan) { p.Routes[0].Upstreams[0].Weight = 0 }, "weight"},
		"negative weight":     {func(p *Plan) { p.Routes[0].Upstreams[0].Weight = -1 }, "weight"},
		"uppercase host":      {func(p *Plan) { p.Routes[0].Hosts = []string{"App.example.com"} }, "host"},
		"deep wildcard":       {func(p *Plan) { p.Routes[0].Hosts = []string{"a.*.example.com"} }, "host"},
		"bad restart":         {func(p *Plan) { p.Containers[0].Restart = "sometimes" }, "restart"},
		"empty service":       {func(p *Plan) { p.Containers[0].Service = "" }, "service"},
		"no upstreams":        {func(p *Plan) { p.Routes[0].Upstreams = nil }, "upstream"},
		"no hosts":            {func(p *Plan) { p.Routes[0].Hosts = nil }, "host"},
		"negative revision":   {func(p *Plan) { p.Revision = -1 }, "revision"},
		"port out of range":   {func(p *Plan) { p.Routes[0].Upstreams[0].Port = 70000 }, "port"},
		"negative memory":     {func(p *Plan) { p.Containers[0].MemoryMB = -1 }, "limits"},
		"service with slash":  {func(p *Plan) { p.Containers[0].Service = "a/b" }, "service"},
		"name with space":     {func(p *Plan) { p.Containers[0].Name = "a b" }, "name"},
		"relative target":     {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Source: "data", Target: "var/lib"}} }, "volume"},
		"root target":         {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Source: "data", Target: "/"}} }, "volume"},
		"target with colon":   {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Source: "data", Target: "/x:rw"}} }, "volume"},
		"unclean target":      {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Source: "data", Target: "/a/../etc"}} }, "volume"},
		"empty source":        {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Target: "/data"}} }, "volume"},
		"source with colon":   {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Source: "/etc:/x", Target: "/data"}} }, "volume"},
		"unclean source path": {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Source: "/srv/../etc", Target: "/data"}} }, "volume"},
		"bad volume name":     {func(p *Plan) { p.Containers[0].Volumes = []Mount{{Source: "../etc", Target: "/data"}} }, "volume"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := minimal()
			tc.mutate(&p)
			err := p.Validate()
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateAcceptsLeadingWildcardAndAllowedRestarts(t *testing.T) {
	p := minimal()
	p.Routes[0].Hosts = []string{"*.zyphron.example", "zyphron.example"}
	for _, r := range []string{"", "no", "unless-stopped", "always", "on-failure"} {
		p.Containers[0].Restart = r
		if err := p.Validate(); err != nil {
			t.Fatalf("restart %q rejected: %v", r, err)
		}
	}
}

func TestSpecHashStable(t *testing.T) {
	a := Container{Service: "web", Image: "img:1", Env: map[string]string{}}
	a.Env["A"], a.Env["B"], a.Env["C"] = "1", "2", "3"
	b := Container{Service: "web", Image: "img:1", Env: map[string]string{}}
	b.Env["C"], b.Env["A"], b.Env["B"] = "3", "1", "2"
	if a.SpecHash() != b.SpecHash() {
		t.Fatal("same container produced different hashes")
	}
	if len(a.SpecHash()) != 64 {
		t.Fatalf("hash %q is not hex sha256", a.SpecHash())
	}
	b.Image = "img:2"
	if a.SpecHash() == b.SpecHash() {
		t.Fatal("different image produced the same hash")
	}
}

// The spec hash decides whether running containers are replaced; a change to its
// format replaces every container on agent upgrade. Pin it.
func TestSpecHashFormatIsStable(t *testing.T) {
	c := Container{Service: "web", Name: "web", Image: "traefik/whoami:v1.10", Env: map[string]string{"A": "1"}}
	const want = "00a4fa34362230e40bb93999fa45aec67d64fee0a39c677c9bf7527c2f0a72e8"
	if got := c.SpecHash(); got != want {
		t.Fatalf("SpecHash changed: %s (update deliberately, knowing it replaces every container)", got)
	}
}

func TestSecurityOptOnlyForSystemComponents(t *testing.T) {
	c := Container{Service: "bk", Name: "bk", Image: "moby/buildkit:v0.35.1-rootless", SecurityOpt: []string{"seccomp=unconfined"}}
	if err := (Plan{Containers: []Container{c}}).Validate(); err == nil || !strings.Contains(err.Error(), "security_opt") {
		t.Fatalf("a server plan weakened container isolation: %v", err)
	}
	c.System = true
	if err := (Plan{Containers: []Container{c}}).Validate(); err != nil {
		t.Fatalf("system component refused: %v", err)
	}
}

// A server plan naming a host file to read into a container's environment
// could lift any root-readable file into a container: system components only.
func TestEnvFileOnlyForSystemComponents(t *testing.T) {
	c := Container{Service: "app", Name: "app", Image: "app:1", EnvFile: "/etc/shadow"}
	if err := (Plan{Containers: []Container{c}}).Validate(); err == nil || !strings.Contains(err.Error(), "env_file") {
		t.Fatalf("env_file on an app container: %v", err)
	}
	c.System = true
	if err := (Plan{Containers: []Container{c}}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateAdopted(t *testing.T) {
	ok := minimal()
	ok.Adopted = []Adopted{{Name: "legacy-db-1", Project: "shop", Networks: []string{"zyphron-shop"}, MemoryMB: 512, Restart: "unless-stopped"}}
	// An adopted container can take traffic: a route may name it.
	ok.Routes = append(ok.Routes, Route{Hosts: []string{"files.example.com"}, Upstreams: []Upstream{{Service: "legacy-db-1", Port: 9000, Weight: 1}}})
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid adopted container refused: %v", err)
	}
	for name, mutate := range map[string]func(*Adopted){
		"no name":          func(a *Adopted) { a.Name = "" },
		"bad name":         func(a *Adopted) { a.Name = "a b" },
		"no project":       func(a *Adopted) { a.Project = "" },
		"bad restart":      func(a *Adopted) { a.Restart = "sometimes" },
		"negative limit":   func(a *Adopted) { a.MemoryMB = -1 },
		"bad network":      func(a *Adopted) { a.Networks = []string{""} },
		"also a container": func(a *Adopted) { a.Name = "web" },
	} {
		p := ok
		p.Adopted = []Adopted{ok.Adopted[0]}
		mutate(&p.Adopted[0])
		if err := p.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	twice := ok
	twice.Adopted = []Adopted{ok.Adopted[0], ok.Adopted[0]}
	if err := twice.Validate(); err == nil {
		t.Error("the same container adopted twice: accepted")
	}
}

// How a change is rolled out is not itself a change: adding "update: recreate"
// for one restart, and removing it afterwards, must not cause another.
func TestSpecHashIgnoresUpdate(t *testing.T) {
	c := Container{Service: "caddy", Name: "caddy", Image: "caddy:2"}
	r := c
	r.Update = UpdateRecreate
	if c.SpecHash() != r.SpecHash() {
		t.Fatal("update: recreate changed the spec hash")
	}
}

func TestSysctlsOnlyForSystemComponents(t *testing.T) {
	c := Container{Service: "web", Name: "web", Image: "img:1", Sysctls: map[string]string{"net.ipv4.tcp_migrate_req": "1"}}
	if err := (Plan{Containers: []Container{c}}).Validate(); err == nil || !strings.Contains(err.Error(), "sysctls") {
		t.Fatalf("a server plan set a kernel setting: %v", err)
	}
	c.System = true
	if err := (Plan{Containers: []Container{c}}).Validate(); err != nil {
		t.Fatal(err)
	}
}
