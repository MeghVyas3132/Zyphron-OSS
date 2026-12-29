package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
)

// Two database servers on one data directory destroy it, whatever the image
// is called.
func TestDatabasesUnderOtherNamesAreAdopted(t *testing.T) {
	for image, change := range map[string]func(*Found){
		"pgvector/pgvector:pg16":            nil,
		"timescale/timescaledb-ha:pg16":     nil,
		"mcr.microsoft.com/mssql/server":    nil,
		"mysql/mysql-server:8":              nil,
		"shop-db":                           func(f *Found) { f.Image.Env = append(f.Image.Env, "PGDATA=/var/lib/postgresql/data") },
		"registry.example.test/team/data:1": func(f *Found) { f.Mounts = []string{"shop_d:/var/lib/mysql"} },
	} {
		if p := Propose("shop", []Found{found("data", image, change)}, Overrides{}); len(p.Services) != 0 || len(p.Adopt) != 1 {
			t.Errorf("%s: %+v", image, p)
		}
	}
	// Being called server does not make a web server a database.
	if p := Propose("shop", []Found{found("web", "shop/server", nil)}, Overrides{}); len(p.Services) != 1 {
		t.Errorf("%+v", p)
	}
}

func TestScaledAndClashingServices(t *testing.T) {
	two := found("web", "shop/web", nil)
	two.Name = "shop-web-2"
	p := Propose("shop", []Found{found("web", "shop/web", nil), two, found("a.b", "shop/x", nil), found("a_b", "shop/y", nil)}, Overrides{})
	got := []string{}
	for _, s := range p.Services {
		got = append(got, fmt.Sprintf("%s*%d", s.Name, s.Replicas))
	}
	if strings.Join(got, " ") != "a-b*0 a-b-2*0 web*2" {
		t.Fatal(got)
	}
}

// What a service does without, and the memory it gets, is said.
func TestNothingIsDroppedSilently(t *testing.T) {
	p := Propose("shop", []Found{found("web", "shop/web", func(f *Found) {
		f.Lost, f.HealthTest, f.UsedMB = []string{"init"}, []string{"CMD", "true"}, 700
	})}, Overrides{Adopt: []string{"databse"}})
	notes := strings.Join(p.Notes, "\n")
	for _, want := range []string{"init", "healthcheck", "1408 MB (it uses 700 MB now)"} {
		if !strings.Contains(notes, want) {
			t.Errorf("no %q in\n%s", want, notes)
		}
	}
	if len(p.Unknown) != 1 || Apply(t.Context(), nil, p, io.Discard) == nil {
		t.Fatalf("a mistyped name passed: %v", p.Unknown)
	}
	p = Propose("shop", []Found{found("web", "shop/web", func(f *Found) { f.StopSignal = "SIGQUIT" })}, Overrides{})
	if len(p.Adopt) != 1 {
		t.Fatalf("%+v", p)
	}
}

type reply struct {
	code int
	msg  string
}

func (r reply) Error() string { return r.msg }
func (r reply) Status() int   { return r.code }

func TestApplyNeverTakesWhatIsThere(t *testing.T) {
	p := Proposal{Project: "shop", Services: []Service{{Name: "api", Image: "sha256:new"}, {Name: "web", Image: "sha256:new"}}, Adopt: []Adopt{{Container: "db"}}}
	for name, c := range map[string]struct {
		answers map[string]any
		err     string
		deploys int
	}{
		"another service of that name": {map[string]any{"GET web/releases": `[{"image":"ghcr.io/x","status":"promoted"}]`}, "already has a service web", 0},
		"stopped half-way before":      {map[string]any{"GET web/releases": `[{"image":"sha256:new","status":"releasing"}]`}, "", 1},
		"the address is taken":         {map[string]any{"POST /v1/projects": reply{409, "shop.example.test is in use: a DNS record"}}, "in use", 0},
		"the project is there":         {map[string]any{"POST /v1/projects": reply{409, "project shop: already exists"}}, "", 2},
		"adopted by another project":   {map[string]any{"POST shop/adopted": reply{409, "exists"}, "GET shop/adopted": `{"adopted":[]}`}, "adopt db", 0},
		"adopted before":               {map[string]any{"POST shop/adopted": reply{409, "exists"}, "GET shop/adopted": `{"adopted":[{"name":"db"}]}`}, "", 2},
	} {
		changes, deploys := 0, 0
		call := func(_ context.Context, method, path string, _, out any) error {
			for k, a := range c.answers {
				m, end, _ := strings.Cut(k, " ")
				if m != method || !strings.HasSuffix(path, end) {
					continue
				}
				if err, ok := a.(error); ok {
					return err
				}
				return json.Unmarshal([]byte(a.(string)), out)
			}
			if method == "GET" {
				return reply{404, "not found"}
			}
			changes++
			if strings.HasSuffix(path, "/deploy") {
				deploys++
			}
			return nil
		}
		err := Apply(t.Context(), call, p, io.Discard)
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %v", name, err)
		}
		if deploys != c.deploys {
			t.Errorf("%s: %d deploys", name, deploys)
		}
		if name == "another service of that name" && changes != 0 {
			t.Errorf("%d changes before the refusal", changes)
		}
	}
}
