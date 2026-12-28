package agent

import (
	"context"
	"slices"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

func webService(replicas int) plan.Service {
	return plan.Service{Project: "demo", Name: "web", Port: 8080, Replicas: replicas,
		Stable:    &plan.Version{ReleaseID: "r1", Container: plan.Container{Image: "web:1", Networks: []string{"zyphron"}}},
		Candidate: &plan.Version{ReleaseID: "r2", Container: plan.Container{Image: "web:2", Networks: []string{"zyphron"}}}}
}

func TestVersionContainerNamesAreUnique(t *testing.T) {
	s := webService(2)
	stable := versionContainers(s, *s.Stable)
	cand := versionContainers(s, *s.Candidate)
	var names []string
	for _, c := range append(stable, cand...) {
		names = append(names, c.Name)
		if c.Service != "demo-web" {
			t.Errorf("%s: service label %q", c.Name, c.Service)
		}
		if !slices.Equal(c.Aliases, []string{c.Name}) {
			t.Errorf("%s: aliases %v, want only its own name", c.Name, c.Aliases)
		}
	}
	want := []string{"demo-web-r1-1", "demo-web-r1-2", "demo-web-r2-1", "demo-web-r2-2"}
	if !slices.Equal(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	if stable[0].Image != "web:1" || cand[0].Image != "web:2" {
		t.Fatal("images not taken from the version")
	}
	if got := versionLabels(s, *s.Candidate)[LabelRelease]; got != "r2" {
		t.Fatalf("release label = %q", got)
	}
}

func route() plan.Route {
	return plan.Route{Hosts: []string{"demo.zyphron.example"}, Upstreams: []plan.Upstream{{Service: "demo-web", Port: 8080, Weight: 1}}}
}

func TestUpstreamsSplitWeightAcrossReplicas(t *testing.T) {
	s := webService(2)
	s.Candidate.Container.Image = "web:2"
	running := map[string]bool{"demo-web-r1-1": true, "demo-web-r1-2": true, "demo-web-r2-1": true, "demo-web-r2-2": false}
	ups := expandUpstreams(route(), map[string]plan.Service{"demo-web": s}, running,
		map[string]map[string]int{"demo-web": {"r1": 90, "r2": 10}})
	got := map[string]int{}
	for _, u := range ups {
		got[u.Service] = u.Weight
		if u.Port != 8080 {
			t.Errorf("%s port %d", u.Service, u.Port)
		}
	}
	want := map[string]int{"demo-web-r1-1": 45, "demo-web-r1-2": 45, "demo-web-r2-1": 10}
	if len(got) != len(want) {
		t.Fatalf("upstreams = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("upstreams = %v, want %v", got, want)
		}
	}
}

func TestUpstreamsSkipStoppedContainers(t *testing.T) {
	s := webService(1)
	ups := expandUpstreams(route(), map[string]plan.Service{"demo-web": s}, map[string]bool{"demo-web-r1-1": true},
		map[string]map[string]int{"demo-web": {"r1": 50, "r2": 50}})
	if len(ups) != 1 || ups[0].Service != "demo-web-r1-1" {
		t.Fatalf("upstreams = %+v", ups)
	}
	// A version at weight 0 gets no upstream.
	ups = expandUpstreams(route(), map[string]plan.Service{"demo-web": s},
		map[string]bool{"demo-web-r1-1": true, "demo-web-r2-1": true}, map[string]map[string]int{"demo-web": {"r1": 100, "r2": 0}})
	if len(ups) != 1 || ups[0].Service != "demo-web-r1-1" {
		t.Fatalf("zero-weight version routed: %+v", ups)
	}
}

func TestUpstreamsPassPlainContainersThrough(t *testing.T) {
	r := plan.Route{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "whoami", Port: 80, Weight: 3}}}
	ups := expandUpstreams(r, nil, nil, nil)
	if len(ups) != 1 || ups[0] != r.Upstreams[0] {
		t.Fatalf("plain upstream changed: %+v", ups)
	}
}

func TestPlainContainersStillReconcile(t *testing.T) {
	rt := runtime.NewFake()
	// A version container owned by the release machine: same service label as
	// another version, different spec. The plan reconciler must leave it alone.
	s := webService(1)
	for _, v := range []plan.Version{*s.Stable, *s.Candidate} {
		c := versionContainers(s, v)[0]
		id, err := rt.Create(context.Background(), c, versionLabels(s, v))
		if err != nil {
			t.Fatal(err)
		}
		_ = rt.Start(context.Background(), id)
	}
	res := ReconcileWith(context.Background(), rt, twoServices(1), fast)
	if len(res.Errors) != 0 || len(res.Started) != 2 || len(res.Removed) != 0 {
		t.Fatalf("plain reconcile changed: %+v", res)
	}
	obs, _ := rt.List(context.Background())
	versions := 0
	for _, o := range obs {
		if o.Labels[LabelRelease] != "" && o.Running {
			versions++
		}
	}
	if versions != 2 {
		t.Fatalf("reconciler touched version containers: %d running", versions)
	}
	if !slices.Contains(rt.Calls, "create web-"+twoServices(1).Containers[0].SpecHash()[:8]) {
		t.Fatalf("plain containers keep their hashed names: %v", rt.Calls)
	}
}

// A new plan names other versions at once; the one with the traffic keeps its
// upstream until the release machine has moved it, or the site would vanish.
func TestUpstreamsKeepAReplacedVersion(t *testing.T) {
	ups := expandUpstreams(route(), map[string]plan.Service{"demo-web": webService(1)},
		map[string]bool{"demo-web-r1-1": true, "demo-web-r0-1": true}, map[string]map[string]int{"demo-web": {"r0": 100}})
	if len(ups) != 1 || ups[0].Service != "demo-web-r0-1" || ups[0].Weight != 100 {
		t.Fatalf("upstreams = %+v", ups)
	}
}
