package agent

import (
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// A path follows its service's running version, and answers 503 while there is
// none rather than falling through to the app.
func TestExpandPaths(t *testing.T) {
	s := plan.Service{Project: "shop", Name: "api", Port: 8080, Replicas: 1, Stable: &plan.Version{ReleaseID: "r1"}}
	h := &plan.HTTPRules{Paths: []plan.PathRule{{Path: "/api/*", Service: s.ID(), Port: 80}, {Path: "/db/*", Service: "old-1", Port: 90}, {Path: "/x", Status: 404}}}
	services := map[string]plan.Service{s.ID(): s}
	name := versionContainers(s, *s.Stable)[0].Name
	got := expandPaths(h, services, map[string]bool{name: true}, map[string]map[string]int{s.ID(): {"r1": 100}})
	if up := got.Paths[0].Upstreams; len(up) != 1 || up[0].Service != name || up[0].Port != 8080 {
		t.Fatalf("service path goes to %+v", up)
	}
	if up := got.Paths[1].Upstreams; len(up) != 1 || up[0].Service != "old-1" || up[0].Port != 90 {
		t.Fatalf("adopted path goes to %+v", up)
	}
	if got.Paths[2].Status != 404 || h.Paths[0].Upstreams != nil {
		t.Fatalf("rules changed: %+v, plan %+v", got.Paths, h.Paths)
	}
	if down := expandPaths(h, services, nil, nil).Paths[0]; down.Status != 503 || down.Service != "" {
		t.Fatalf("with nothing running: %+v", down)
	}
}

// A new release of a path's service must reach Caddy, though the route's own
// upstreams stay the same.
func TestPathReleaseChangesRoutes(t *testing.T) {
	route := func(release string) []plan.Route {
		s := plan.Service{Project: "shop", Name: "api", Port: 8080, Replicas: 1, Stable: &plan.Version{ReleaseID: release}}
		h := expandPaths(&plan.HTTPRules{Paths: []plan.PathRule{{Path: "/api/*", Service: s.ID(), Port: 8080}}}, map[string]plan.Service{s.ID(): s},
			map[string]bool{versionContainers(s, *s.Stable)[0].Name: true}, map[string]map[string]int{s.ID(): {release: 100}})
		return []plan.Route{{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "web", Port: 80, Weight: 1}}, HTTP: h}}
	}
	if routesHash(route("r1")) == routesHash(route("r2")) {
		t.Fatal("the new release would never be loaded into Caddy")
	}
}
