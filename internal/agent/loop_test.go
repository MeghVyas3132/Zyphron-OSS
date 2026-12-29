package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// pollServer offers p to whoever holds an older plan and records the polls.
type pollServer struct {
	mu    sync.Mutex
	p     plan.Plan
	waits []int // of polls that had p already
	polls int
}

func (s *pollServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/agent/plan" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polls++
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if after < s.p.Revision {
		_ = json.NewEncoder(w).Encode(s.p)
		return
	}
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	s.waits = append(s.waits, wait)
	time.Sleep(10 * time.Millisecond)
	w.WriteHeader(http.StatusNoContent)
}

func (s *pollServer) asked() (polls int, waits []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.polls, append([]int(nil), s.waits...)
}

// The keeper gives a new server a minute to answer a poll begun after the
// switch: one that waits half a minute for a plan would leave no time for it.
func TestShortPollsWhileZyphronsServerIsReleased(t *testing.T) {
	version := func(id string) *plan.Version {
		return &plan.Version{ReleaseID: id, Container: plan.Container{Image: "zyphron:" + id}}
	}
	pol := plan.DefaultReleasePolicy()
	p := validPlan(5)
	p.Services = []plan.Service{{Project: "zyphron", Name: "server", Port: 7800, SelfDeploy: true, Release: &pol, Stable: version("r1"), Candidate: version("r2")}}
	for _, restarted := range []bool{false, true} {
		ps := &pollServer{p: p}
		srv := httptest.NewServer(ps)
		t.Cleanup(srv.Close)
		c := cfg(t, srv.URL, runtime.NewFake(), nil)
		if restarted {
			if err := (Store{Path: c.StatePath}).Save(p); err != nil {
				t.Fatal(err)
			}
		}
		runAgent(t, c)
		waitUntil(t, "polls", func() bool { _, w := ps.asked(); return len(w) > 3 })
		if _, w := ps.asked(); w[0] != 5 || w[3] != 5 {
			t.Fatalf("restarted %v: waits %v, want 5 s each", restarted, w)
		}
		p := p
		p.Revision++
		p.Services = []plan.Service{{Project: "zyphron", Name: "server", Port: 7800, SelfDeploy: true, Stable: version("r2")}}
		ps.mu.Lock()
		ps.p, ps.waits = p, nil
		ps.mu.Unlock()
		waitUntil(t, "polls after the release", func() bool { _, w := ps.asked(); return len(w) > 3 })
		if _, w := ps.asked(); w[3] != 30 {
			t.Fatalf("waits %v after the release, want 30 s", w)
		}
	}
}

// A deleted service leaves nothing running, its release command included.
func TestOrphansOfADeletedService(t *testing.T) {
	rt := runtime.NewFake()
	job := func(name, command string) string {
		return rt.Add(runtime.Observed{Name: name, Running: true, Labels: map[string]string{runtime.LabelJob: "true", release.LabelCommand: command}})
	}
	gone, kept := job("a", "demo-old/r1"), job("b", "demo-web/r1")
	backup := rt.Add(runtime.Observed{Name: "c", Running: true, Labels: map[string]string{runtime.LabelJob: "true"}})
	version := rt.Add(runtime.Observed{Name: "demo-old-r1-1", Running: true, Labels: map[string]string{LabelManaged: "true", LabelService: "demo-old", LabelRelease: "r1"}})
	if err := removeOrphanVersions(t.Context(), rt, map[string]bool{"demo-web": true}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{gone: false, version: false, kept: true, backup: true} {
		if o, ok := rt.Get(id); ok != want {
			t.Errorf("%s %+v: there %v, want %v", id, o, ok, want)
		}
	}
}
