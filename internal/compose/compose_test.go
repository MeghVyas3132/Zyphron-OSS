package compose

import (
	"reflect"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func found(service, image string, change func(*Found)) Found {
	f := Found{Inspected: runtime.Inspected{Name: "shop-" + service + "-1", Image: image, ImageID: "sha256:" + service, Running: true,
		Labels:   map[string]string{"com.docker.compose.project": "shop", "com.docker.compose.service": service},
		Networks: []string{"shop_default"}, Env: []string{"PATH=/usr/bin"}},
		Image: runtime.ImageDefaults{Env: []string{"PATH=/usr/bin"}, Command: []string{"serve"}}}
	f.Command = []string{"serve"}
	if change != nil {
		change(&f)
	}
	return f
}

func TestPropose(t *testing.T) {
	cs := []Found{
		found("web", "shop/web:latest", func(f *Found) {
			f.Env = append(f.Env, "DATABASE_URL=postgres://db/app")
			f.Exposed = []string{"3000/tcp"}
			f.Ports = []string{"127.0.0.1:3000->3000/tcp"}
			f.MemoryMB = 512
		}),
		found("db", "postgres:16-alpine", func(f *Found) {
			f.Mounts = []string{"shop_pgdata:/var/lib/postgresql/data"}
			f.Exposed = []string{"5432/tcp"}
		}),
		found("Worker_1", "shop/web:latest", func(f *Found) { f.Command = []string{"worker", "--queue", "mail"} }),
		found("grafana", "grafana/grafana:11", func(f *Found) {
			f.Mounts = []string{"shop_grafana:/var/lib/grafana", "/srv/prov:/etc/grafana/provisioning:ro"}
			f.Labels[LabelWorkingDir] = "/srv"
			f.Exposed = []string{"3000/tcp"}
		}),
		found("old", "busybox", func(f *Found) { f.Running = false }),
	}
	p := Propose("shop", cs, Overrides{})

	if len(p.Adopt) != 1 || p.Adopt[0].Container != "shop-db-1" || !strings.Contains(p.Adopt[0].Why, "postgres") {
		t.Fatalf("adopt %+v", p.Adopt)
	}
	byName := map[string]Service{}
	for _, s := range p.Services {
		byName[s.Name] = s
	}
	web := byName["web"]
	if web.Image != "sha256:web" || web.Port != 3000 || web.Env["DATABASE_URL"] != "postgres://db/app" || web.Env["PATH"] != "" ||
		web.MemoryMB != 512 || web.Command != nil || !reflect.DeepEqual(web.Networks, []string{"shop_default"}) {
		t.Fatalf("web %+v", web)
	}
	worker := byName["worker-1"]
	if worker.Port != 0 || !reflect.DeepEqual(worker.Command, []string{"worker", "--queue", "mail"}) {
		t.Fatalf("worker %+v", worker)
	}
	g := byName["grafana"]
	if !reflect.DeepEqual(g.Volumes, []plan.Mount{{Source: "shop_grafana", Target: "/var/lib/grafana"},
		{Source: "/srv/prov", Target: "/etc/grafana/provisioning", ReadOnly: true}}) {
		t.Fatalf("grafana volumes %+v", g.Volumes)
	}
	notes := strings.Join(p.Notes, "\n")
	for _, want := range []string{"shop-old-1", "not running", "127.0.0.1:3000", "shop_grafana", "/srv/prov is inside"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
	if _, ok := byName["old"]; ok {
		t.Error("a stopped container was proposed")
	}

	// The owner decides: grafana adopted, db moved as a service.
	p = Propose("shop", cs, Overrides{Adopt: []string{"grafana"}, Service: []string{"db"}})
	names := map[string]bool{}
	for _, a := range p.Adopt {
		names[a.Container] = true
	}
	if !names["shop-grafana-1"] || names["shop-db-1"] {
		t.Fatalf("overridden adopt %+v", p.Adopt)
	}
}

func TestServiceName(t *testing.T) {
	for in, want := range map[string]string{"web": "web", "Worker_1": "worker-1", "a.very-long_service.name.that-goes-on": "a-very-long-service-name",
		"pr1-x": "svc-pr1-x", "-x-": "x"} {
		if got := serviceName(in); got != want {
			t.Errorf("serviceName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A changed entrypoint cannot be expressed as a service: it is said, and the
// container is proposed for adoption instead.
func TestEntrypointOverrideIsAdopted(t *testing.T) {
	p := Propose("shop", []Found{found("job", "shop/web:latest", func(f *Found) {
		f.Entrypoint = []string{"/bin/sh", "-c"}
		f.Image.Entrypoint = []string{"/docker-entrypoint.sh"}
	})}, Overrides{})
	if len(p.Services) != 0 || len(p.Adopt) != 1 || !strings.Contains(p.Adopt[0].Why, "entrypoint") {
		t.Fatalf("%+v", p)
	}
}

// No EXPOSE in the image: the one published port is the one to route to;
// with none at all, the proposal says it becomes a worker.
func TestPortWithoutExpose(t *testing.T) {
	p := Propose("shop", []Found{
		found("api", "shop/api", func(f *Found) { f.Ports = []string{"0.0.0.0:8080->8080/tcp"} }),
		found("bot", "shop/bot", nil),
	}, Overrides{})
	byName := map[string]Service{}
	for _, s := range p.Services {
		byName[s.Name] = s
	}
	if byName["api"].Port != 8080 || byName["bot"].Port != 0 {
		t.Fatalf("ports %+v", p.Services)
	}
	if !strings.Contains(strings.Join(p.Notes, "\n"), "shop-bot-1 exposes no port") {
		t.Fatalf("notes %v", p.Notes)
	}
}

// A copy that lost its user or privileges would not be the same app: such a
// container is adopted, and only the owner can say otherwise.
func TestInexpressibleSettingsAreAdopted(t *testing.T) {
	for want, change := range map[string]func(*Found){
		`user "1001:1001"`:   func(f *Found) { f.User = "1001:1001" },
		`working_dir "/app"`: func(f *Found) { f.WorkingDir = "/app" },
		"privileged":         func(f *Found) { f.Special = []string{"privileged", "devices"} },
	} {
		fs := []Found{found("mcp", "node", change)}
		p := Propose("shop", fs, Overrides{})
		if len(p.Services) != 0 || len(p.Adopt) != 1 || !strings.Contains(p.Adopt[0].Why, want) {
			t.Errorf("%s: %+v", want, p)
		}
		p = Propose("shop", fs, Overrides{Service: []string{"mcp"}})
		if len(p.Services) != 1 || !strings.Contains(strings.Join(p.Notes, " "), "WITHOUT its "+want) {
			t.Errorf("%s, forced: %+v", want, p)
		}
	}
	p := Propose("shop", []Found{found("web", "node", func(f *Found) {
		f.User, f.Image.User, f.Hardened, f.Aliases = "node", "node", true, []string{"shop-web"}
	})}, Overrides{})
	notes := strings.Join(p.Notes, " ")
	if len(p.Services) != 1 || !strings.Contains(notes, "no-new-privileges") || !strings.Contains(notes, "shop-web") {
		t.Errorf("%+v", p)
	}
}
