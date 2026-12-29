package api

import (
	"net/http"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// A list the owner sends replaces the old one: nothing an entry leaves out
// comes from the entry that was in its place.
func TestListsAreReplacedAsAWhole(t *testing.T) {
	web := running("web", 8080)
	web.Cron = []plan.CronJob{{Name: "report", Schedule: "0 1 * * *", Command: []string{"a", "b"}, Timezone: "Asia/Kolkata", TimeoutSec: 60},
		{Name: "backup", Schedule: "0 2 * * *", Command: []string{"b"}}}
	web.Volumes = []plan.Mount{{Source: "conf", Target: "/conf", ReadOnly: true}, {Source: "data", Target: "/data"}}
	e := newMemEnv(t, compile.Project{Name: "shop", Services: []compile.Service{web}})

	e.call("PUT", "/v1/projects/shop/services/web", `{"cron":[{"name":"backup","schedule":"0 2 * * *","command":["b"]}],
		"volumes":[{"source":"data","target":"/data"},{"source":"conf","target":"/conf"}]}`, http.StatusOK)
	got := e.service("shop", "web")
	if len(got.Cron) != 1 || got.Cron[0].Timezone != "" || got.Cron[0].TimeoutSec != 0 {
		t.Errorf("cron %+v", got.Cron)
	}
	if len(got.Volumes) != 2 || got.Volumes[0].ReadOnly || got.Volumes[1].ReadOnly {
		t.Errorf("volumes %+v", got.Volumes)
	}
	// What is not named stays.
	e.call("PUT", "/v1/projects/shop/services/web", `{"replicas":1}`, http.StatusOK)
	if got := e.service("shop", "web"); len(got.Cron) != 1 || len(got.Volumes) != 2 {
		t.Errorf("a field left out changed: %+v", got)
	}
}

// A path rule whose service has no release any more (its first one failed)
// answers 503; it does not stop the plan of every other project.
func TestPathToAServiceThatIsGone(t *testing.T) {
	api := compile.Service{Name: "api", Port: 8080, Replicas: 1, Candidate: &compile.Release{ID: "r1", Image: "img/api"}}
	e := newMemEnv(t, compile.Project{Name: "shop", Services: []compile.Service{running("web", 8080), api}},
		compile.Project{Name: "other", Services: []compile.Service{running("app", 8080)}})
	paths := func() []plan.PathRule {
		p, _ := e.LatestPlan(t.Context())
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
		for _, r := range p.Routes {
			if r.Upstreams[0].Service == "shop-web" {
				return r.HTTP.Paths
			}
		}
		return nil
	}
	const rule = `{"http":{"paths":[{"path":"/api/*","service":"shop-api","port":8080,"strip_prefix":true}]}}`
	e.call("PUT", "/v1/projects/shop/services/web", rule, http.StatusOK)

	s, _ := findService(e.snap, "shop", "api")
	s.Candidate = nil // its first release failed
	e.call("PUT", "/v1/projects/other/services/app", `{"replicas":2}`, http.StatusOK)
	if got := paths(); len(got) != 1 || got[0].Status != 503 || got[0].Service != "" {
		t.Fatalf("paths %+v", got)
	}
	e.call("PUT", "/v1/projects/shop/services/web", `{"replicas":2}`, http.StatusOK)
	// The rule itself stays, and works again with the next release.
	e.call("POST", "/v1/projects/shop/services/api/deploy", `{"image":"img/api:2"}`, http.StatusCreated)
	if got := paths(); len(got) != 1 || got[0].Service != "shop-api" || !got[0].StripPrefix {
		t.Fatalf("paths %+v", got)
	}
	// A new rule to a service that does not run is still refused.
	e.call("PUT", "/v1/projects/other/services/app", `{"http":{"paths":[{"path":"/x","service":"shop-nope","port":80}]}}`, http.StatusBadRequest)
}

// Adopting a container under a name something else has is refused before it is
// stored: with it no plan could be published any more.
func TestAdoptRefusesATakenName(t *testing.T) {
	e := newMemEnv(t, compile.Project{Name: "shop", Services: []compile.Service{running("web", 8080)}})
	e.call("POST", "/v1/projects/shop/adopted", `{"name":"shop-web"}`, http.StatusBadRequest)
	if got := e.project("shop").Adopted; len(got) != 0 {
		t.Fatalf("refused, yet stored: %+v", got)
	}
	e.call("PUT", "/v1/projects/shop/services/web", `{"replicas":2}`, http.StatusOK)
	e.call("POST", "/v1/projects/shop/adopted", `{"name":"old-web-1"}`, http.StatusCreated)
}
