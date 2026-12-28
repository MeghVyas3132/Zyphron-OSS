package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func TestExisting(t *testing.T) {
	rt := runtime.NewFake()
	of := func(svc string) map[string]string {
		return map[string]string{compose.LabelProject: "shop", compose.LabelService: svc}
	}
	rt.AddInspected(runtime.Inspected{Name: "shop-web-1", Image: "shop/web", ImageID: "sha256:web", Running: true, Labels: of("web"),
		Env: []string{"KEY=secret"}, Exposed: []string{"3000/tcp"}, Restart: "always"})
	rt.AddInspected(runtime.Inspected{Name: "shop-db-1", Image: "postgres:17", ImageID: "sha256:pg", Running: true, Labels: of("db")})
	rt.AddInspected(runtime.Inspected{Name: "status", Image: "status", ImageID: "sha256:s", Running: true, Exposed: []string{"80/tcp"}})
	rt.AddInspected(runtime.Inspected{Name: "own", Image: "x", Running: true, Labels: map[string]string{runtime.LabelManaged: "true"}})
	ask := func(q plan.Ask) plan.Answer { return answerer{rt: rt}.answer(t.Context(), q) }

	got := ask(plan.Ask{Existing: &plan.ExistingAsk{}}).Existing
	if len(got) != 2 || got[0].App != "shop" || len(got[0].Containers) != 2 || got[1].App != "container:status" || got[1].Name != "status" {
		t.Fatalf("%+v", got)
	}

	// What reaches the server still says which image runs: databases are told by it.
	var found []compose.Found
	if err := json.Unmarshal(ask(plan.Ask{Existing: &plan.ExistingAsk{App: "shop"}}).Found, &found); err != nil {
		t.Fatal(err)
	}
	p := compose.Propose("shop", found, compose.Overrides{})
	if len(p.Adopt) != 1 || p.Adopt[0].Container != "shop-db-1" || len(p.Services) != 1 || p.Services[0].Env["KEY"] != "secret" || p.Services[0].Port != 3000 {
		t.Fatalf("%+v", p)
	}
	if err := json.Unmarshal(ask(plan.Ask{Existing: &plan.ExistingAsk{App: "container:status"}}).Found, &found); err != nil {
		t.Fatal(err)
	}
	if p := compose.Propose("status", found, compose.Overrides{}); len(p.Services) != 1 || p.Services[0].Name != "status" {
		t.Fatalf("%+v", p)
	}
}

func TestPower(t *testing.T) {
	rt := runtime.NewFake()
	web := rt.AddInspected(runtime.Inspected{Name: "old-web", Running: true, Restart: "always"})
	own := rt.AddInspected(runtime.Inspected{Name: "own", Running: true, Labels: map[string]string{runtime.LabelManaged: "true"}})
	ask := func(name string, start bool) string {
		return answerer{rt: rt}.answer(t.Context(), plan.Ask{Power: &plan.PowerAsk{Container: name, Start: start}}).Error
	}
	if err := ask("own", false); !strings.Contains(err, "Zyphron runs this") {
		t.Fatal(err)
	}
	if err := ask("nope", false); !strings.Contains(err, "no container") {
		t.Fatal(err)
	}
	if err := ask("", false); err == "" {
		t.Fatal("stopped a container without a name")
	}
	if o, _ := rt.Get(own); !o.Running {
		t.Fatal("stopped Zyphron's own")
	}
	if err := ask("old-web", false); err != "" {
		t.Fatal(err)
	}
	in, _ := rt.Inspect(t.Context(), web)
	if o, ok := rt.Get(web); !ok || o.Running || in.Restart != "unless-stopped" {
		t.Fatalf("%+v %+v", o, in)
	}
	if err := ask("old-web", true); err != "" {
		t.Fatal(err)
	}
	if o, _ := rt.Get(web); !o.Running {
		t.Fatal("not started again")
	}
}
