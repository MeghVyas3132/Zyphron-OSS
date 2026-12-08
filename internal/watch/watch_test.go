package watch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/notify"
)

type mailbox struct {
	mu   sync.Mutex
	sent []notify.Message
}

func (m *mailbox) Send(_ context.Context, msg notify.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, msg)
	return nil
}

func (m *mailbox) subjects() string {
	var s []string
	for _, msg := range m.sent {
		s = append(s, msg.Subject)
	}
	return strings.Join(s, " | ")
}

// fakeServer is the Zyphron server as the watcher sees it.
type fakeServer struct {
	mu      sync.Mutex
	down    bool
	targets []string
	beats   []Heartbeat
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	if r.Header.Get("Authorization") != "Bearer watch-tok" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/v1/watch/targets":
		_ = json.NewEncoder(w).Encode(f.targets)
	case "/v1/watch/heartbeat":
		var hb Heartbeat
		_ = json.NewDecoder(r.Body).Decode(&hb)
		f.beats = append(f.beats, hb)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

type siteState struct {
	mu   sync.Mutex
	code int
}

func (s *siteState) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.WriteHeader(s.code)
}

func newWatcher(t *testing.T) (*Watcher, *fakeServer, *siteState, *mailbox) {
	t.Helper()
	site := &siteState{code: 200}
	siteSrv := httptest.NewServer(site)
	t.Cleanup(siteSrv.Close)
	fs := &fakeServer{targets: []string{siteSrv.URL + "/healthz"}}
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	mb := &mailbox{}
	w := &Watcher{Server: srv.URL, Token: "watch-tok", Cache: filepath.Join(t.TempDir(), "targets.json"),
		Mailer: mb, From: "watch@example.com", To: []string{"ops@example.com"}}
	return w, fs, site, mb
}

func TestWatcherEmailsWhenServerUnreachable(t *testing.T) {
	w, fs, _, mb := newWatcher(t)
	ctx := context.Background()
	w.Tick(ctx)
	fs.down = true
	w.Tick(ctx)
	if len(mb.sent) != 0 {
		t.Fatalf("one failure emailed: %s", mb.subjects())
	}
	w.Tick(ctx)
	w.Tick(ctx)
	if len(mb.sent) != 1 || !strings.Contains(mb.sent[0].Subject, "unreachable") || mb.sent[0].To[0] != "ops@example.com" {
		t.Fatalf("after two failures: %s", mb.subjects())
	}
	fs.down = false
	w.Tick(ctx)
	w.Tick(ctx)
	if len(mb.sent) != 2 || !strings.Contains(mb.sent[1].Subject, "reachable again") {
		t.Fatalf("recovery: %s", mb.subjects())
	}
}

func TestWatcherUsesCachedTargets(t *testing.T) {
	w, fs, site, _ := newWatcher(t)
	ctx := context.Background()
	w.Tick(ctx) // fetches and caches the targets
	fs.down = true
	site.code = 503
	w.Tick(ctx)
	w.Tick(ctx)
	got := w.States()
	if len(got) != 1 || got[0].OK {
		t.Fatalf("site not probed from the cache while the server is down: %+v", got)
	}
	// A fresh watcher (restart) with the server down still has the cache.
	w2 := &Watcher{Server: w.Server, Token: "watch-tok", Cache: w.Cache, Mailer: &mailbox{}}
	w2.Tick(ctx)
	if len(w2.States()) != 1 {
		t.Fatalf("restarted watcher lost its targets: %+v", w2.States())
	}
}

// A site is down after two failed probes in a row; the heartbeat carries it.
// With the server down too, the watcher emails it itself.
func TestSiteDownReportedAndEmailedWhenServerIsDown(t *testing.T) {
	w, fs, site, mb := newWatcher(t)
	ctx := context.Background()
	site.code = 502
	w.Tick(ctx)
	if last := fs.beats[len(fs.beats)-1]; !last.Probes[0].OK {
		t.Fatal("down after one failure")
	}
	w.Tick(ctx)
	if last := fs.beats[len(fs.beats)-1]; last.Probes[0].OK || last.Probes[0].Status != 502 {
		t.Fatalf("heartbeat %+v", last)
	}
	if len(mb.sent) != 0 {
		t.Fatalf("emailed while the server could: %s", mb.subjects())
	}
	site.code = 200
	w.Tick(ctx)
	fs.down = true
	w.Tick(ctx)
	w.Tick(ctx) // server unreachable now
	site.code = 500
	w.Tick(ctx)
	w.Tick(ctx)
	if !strings.Contains(mb.subjects(), "down") {
		t.Fatalf("site down with the server down: %s", mb.subjects())
	}
}

// A site that goes down as the server stops answering: the server never got
// the change, so the watcher must email it once it knows the server is down.
func TestSiteDownJustAsServerGoesDownIsEmailed(t *testing.T) {
	w, fs, site, mb := newWatcher(t)
	ctx := context.Background()
	w.Tick(ctx) // all up, delivered
	site.code = 502
	w.Tick(ctx) // first failure: still up
	fs.mu.Lock()
	fs.down = true
	fs.mu.Unlock()
	w.Tick(ctx) // site judged down; first heartbeat lost
	w.Tick(ctx) // second heartbeat lost: server unreachable
	if !strings.Contains(mb.subjects(), "is down") {
		t.Fatalf("the site's change was never emailed: %s", mb.subjects())
	}
	w.Tick(ctx)
	if n := strings.Count(mb.subjects(), "is down"); n != 1 {
		t.Fatalf("emailed %d times: %s", n, mb.subjects())
	}
}

// The first heartbeat after an outage names the states the watcher already
// emailed, so the server records them without emailing them again.
func TestHeartbeatAfterOutageNamesWhatWasEmailed(t *testing.T) {
	w, fs, site, mb := newWatcher(t)
	ctx := context.Background()
	w.Tick(ctx) // all up, delivered
	fs.mu.Lock()
	fs.down = true
	fs.mu.Unlock()
	site.code = 502
	w.Tick(ctx)
	w.Tick(ctx) // server unreachable, site down: emailed by the watcher
	if !strings.Contains(mb.subjects(), "is down") {
		t.Fatalf("not emailed: %s", mb.subjects())
	}
	fs.mu.Lock()
	fs.down = false
	fs.mu.Unlock()
	w.Tick(ctx)
	fs.mu.Lock()
	last := fs.beats[len(fs.beats)-1]
	fs.mu.Unlock()
	if len(last.Emailed) != 1 {
		t.Fatalf("heartbeat after the outage: %+v", last)
	}
	for u, ok := range last.Emailed {
		if !strings.HasPrefix(u, "http") || ok {
			t.Fatalf("emailed %v", last.Emailed)
		}
	}
	w.Tick(ctx)
	fs.mu.Lock()
	next := fs.beats[len(fs.beats)-1]
	fs.mu.Unlock()
	if len(next.Emailed) != 0 {
		t.Fatalf("still naming emailed states once the server knows: %+v", next)
	}
}
