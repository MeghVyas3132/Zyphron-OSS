package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func watchFake() *fakeStore {
	f := newFake()
	f.tokens["watch-t"] = "watch"
	f.plans = []plan.Plan{{Revision: 3, Routes: []plan.Route{
		{Hosts: []string{"shop.zyphron.example", "www.shop.example"}, HealthPath: "/healthz",
			Upstreams: []plan.Upstream{{Service: "shop-web", Port: 8080, Weight: 1}}},
		{Hosts: []string{"blog.zyphron.example"}, Upstreams: []plan.Upstream{{Service: "blog-web", Port: 80, Weight: 1}}},
		// Previews come and go with pull requests: not watched.
		{Hosts: []string{"pr-3-shop.zyphron.example"}, Preview: true, Upstreams: []plan.Upstream{{Service: "shop-pr3-web", Port: 8080, Weight: 1}}},
	}}}
	return f
}

func TestHeartbeatNeedsWatchToken(t *testing.T) {
	h := New(watchFake(), nil)
	for _, tok := range []string{"owner-t", "agent-t", ""} {
		if rec := do(t, h, "POST", "/v1/watch/heartbeat", tok, `{"probes":[]}`); rec.Code != http.StatusUnauthorized {
			t.Fatalf("token %q: %d", tok, rec.Code)
		}
		if rec := do(t, h, "GET", "/v1/watch/targets", tok, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("targets with %q: %d", tok, rec.Code)
		}
	}
	// And a watch token can do nothing else.
	if rec := do(t, h, "GET", "/v1/agent/plan?after=0&wait=0", "watch-t", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("plan with a watch token: %d", rec.Code)
	}
	if rec := do(t, h, "POST", "/v1/watch/heartbeat", "watch-t", `{"probes":[]}`); rec.Code != http.StatusNoContent {
		t.Fatalf("watch token: %d %s", rec.Code, rec.Body)
	}
}

func TestWatchTargetsAreThePlansHosts(t *testing.T) {
	rec := do(t, New(watchFake(), nil), "GET", "/v1/watch/targets", "watch-t", "")
	var got []string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	want := []string{"https://blog.zyphron.example/", "https://shop.zyphron.example/healthz", "https://www.shop.example/healthz"}
	if !slices.Equal(got, want) {
		t.Fatalf("targets %v", got)
	}
}

// A change the watcher already emailed while the server was down is recorded
// as an incident, but not emailed again.
func TestSiteChangeEmailedByWatcherIsNotEmailedAgain(t *testing.T) {
	f := watchFake()
	h := NewWith(Config{Store: f, Notifier: &notified{}})
	for _, body := range []string{
		`{"probes":[{"url":"https://shop.zyphron.example/healthz","ok":true,"status":200}]}`,
		`{"probes":[{"url":"https://shop.zyphron.example/healthz","ok":false,"status":502}],"emailed":{"https://shop.zyphron.example/healthz":false}}`,
	} {
		if rec := do(t, h, "POST", "/v1/watch/heartbeat", "watch-t", body); rec.Code != http.StatusNoContent {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	if len(f.events) != 1 {
		t.Fatalf("events %+v", f.events)
	}
	for _, e := range f.events {
		if e.Kind != KindSiteDown || !e.Notified {
			t.Fatalf("event %+v", e)
		}
	}
}

func TestSiteDownIncidentFromHeartbeats(t *testing.T) {
	f, n := watchFake(), &notified{}
	h := NewWith(Config{Store: f, Notifier: n})
	beat := func(ok bool) {
		t.Helper()
		body := `{"probes":[{"url":"https://shop.zyphron.example/healthz","ok":` + map[bool]string{true: "true", false: "false"}[ok] + `,"status":502,"ms":40}]}`
		if rec := do(t, h, "POST", "/v1/watch/heartbeat", "watch-t", body); rec.Code != http.StatusNoContent {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	beat(true)
	beat(false)
	beat(false)
	beat(true)
	var kinds []string
	for _, e := range f.events {
		kinds = append(kinds, e.Kind+": "+e.Message)
	}
	slices.Sort(kinds)
	// Sorted, ".resolved" comes before ": ".
	if len(kinds) != 2 || !strings.HasPrefix(kinds[1], KindSiteDown+": ") || !strings.Contains(kinds[1], "502") ||
		!strings.HasPrefix(kinds[0], KindSiteDown+".resolved: ") || len(n.ids) != 2 {
		t.Fatalf("events %v, notified %v", kinds, n.ids)
	}
}
