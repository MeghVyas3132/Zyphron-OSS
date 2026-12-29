package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

type fakeStore struct {
	mu     sync.Mutex
	tokens map[string]string // plain -> kind
	plans  []plan.Plan
	seq    int64
	events map[string]release.Event
	status plan.Status
	audits []string
	dbDown bool
	watch  []byte
}

func newFake() *fakeStore {
	return &fakeStore{tokens: map[string]string{"owner-t": "owner", "agent-t": "agent"}}
}

func (f *fakeStore) CheckToken(_ context.Context, plain, kind string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens[plain] == kind, nil
}
func (f *fakeStore) PutPlan(_ context.Context, p plan.Plan) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	p.Revision = f.seq
	f.plans = append(f.plans, p)
	return p.Revision, nil
}
func (f *fakeStore) RecordEvents(_ context.Context, evs []release.Event) ([]release.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events == nil {
		f.events = map[string]release.Event{}
	}
	var fresh []release.Event
	for _, e := range evs {
		if _, ok := f.events[e.ID]; !ok {
			f.events[e.ID] = e
			fresh = append(fresh, e)
		}
	}
	return fresh, nil
}
func (f *fakeStore) LatestRevision(context.Context) (int64, error) {
	if f.dbDown {
		return 0, errors.New("dial tcp 127.0.0.1:5433: connect: connection refused")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.plans); n > 0 {
		return f.plans[n-1].Revision, nil
	}
	return 0, nil
}
func (f *fakeStore) AdvanceRevisions(_ context.Context, past int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq = max(f.seq, past)
	return nil
}
func (f *fakeStore) WaitForPlanAfter(ctx context.Context, rev int64) (plan.Plan, bool, error) {
	for {
		f.mu.Lock()
		if n := len(f.plans); n > 0 && f.plans[n-1].Revision > rev {
			p := f.plans[n-1]
			f.mu.Unlock()
			return p, true, nil
		}
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return plan.Plan{}, false, nil
		case <-time.After(10 * time.Millisecond):
		}
	}
}
func (f *fakeStore) RecordAgentStatus(_ context.Context, s plan.Status) error {
	f.mu.Lock()
	f.status = s
	f.mu.Unlock()
	return nil
}
func (f *fakeStore) SwapWatchHeartbeat(ctx context.Context, body []byte, events func([]byte) []release.Event) ([]release.Event, error) {
	f.mu.Lock()
	evs := events(f.watch)
	f.watch = body
	f.mu.Unlock()
	return f.RecordEvents(ctx, evs)
}
func (f *fakeStore) Audit(_ context.Context, actor, action string, _ any) error {
	f.mu.Lock()
	f.audits = append(f.audits, actor+" "+action)
	f.mu.Unlock()
	return nil
}

const validBody = `{"containers":[{"service":"web","name":"web","image":"img:1"}],
 "routes":[{"hosts":["a.example.com"],"upstreams":[{"service":"web","port":80,"weight":1}]}]}`

func do(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthz(t *testing.T) {
	if rec := do(t, New(newFake(), nil), "GET", "/healthz", "", ""); rec.Code != 200 {
		t.Fatalf("healthz = %d", rec.Code)
	}
}

func TestPlanRequiresAgentToken(t *testing.T) {
	h := New(newFake(), nil)
	for _, tok := range []string{"", "nope", "owner-t"} {
		if rec := do(t, h, "GET", "/v1/agent/plan?after=0&wait=0", tok, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("token %q: status %d, want 401", tok, rec.Code)
		}
	}
	if rec := do(t, h, "PUT", "/v1/plan", "agent-t", validBody); rec.Code != http.StatusUnauthorized {
		t.Fatalf("agent token could put a plan: %d", rec.Code)
	}
}

func TestPutPlanThenAgentFetches(t *testing.T) {
	f := newFake()
	h := New(f, nil)
	rec := do(t, h, "PUT", "/v1/plan", "owner-t", validBody)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"revision":1`) {
		t.Fatalf("put = %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", "/v1/agent/plan?after=0&wait=1", "agent-t", "")
	var p plan.Plan
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.Revision != 1 {
		t.Fatalf("fetch = %d %s", rec.Code, rec.Body)
	}
	if len(f.audits) != 1 || f.audits[0] != "owner plan.put" {
		t.Fatalf("audit = %v", f.audits)
	}
}

func TestPutPlanValidation400(t *testing.T) {
	h := New(newFake(), nil)
	bad := strings.Replace(validBody, `"img:1"`, `""`, 1)
	rec := do(t, h, "PUT", "/v1/plan", "owner-t", bad)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "image") {
		t.Fatalf("invalid plan: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "PUT", "/v1/plan", "owner-t", "{not json"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json: %d", rec.Code)
	}
}

func TestLongPoll204AfterWait(t *testing.T) {
	h := New(newFake(), nil)
	start := time.Now()
	rec := do(t, h, "GET", "/v1/agent/plan?after=0&wait=1", "agent-t", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204", rec.Code)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 3*time.Second {
		t.Fatalf("waited %s, want about 1s", d)
	}
	if rec := do(t, h, "GET", "/v1/agent/plan?after=0&wait=999", "agent-t", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("wait above 60 accepted: %d", rec.Code)
	}
}

func TestBodyTooLarge413(t *testing.T) {
	big := `{"containers":[{"service":"web","name":"web","image":"` + strings.Repeat("x", 2<<20) + `"}]}`
	if rec := do(t, New(newFake(), nil), "PUT", "/v1/plan", "owner-t", big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", rec.Code)
	}
}

func TestAgentStatus(t *testing.T) {
	f := newFake()
	h := New(f, nil)
	rec := do(t, h, "POST", "/v1/agent/status", "agent-t", `{"revision":4,"errors":{"api":"boom"},"observed_at":"2026-12-04T00:00:00Z"}`)
	if rec.Code != http.StatusNoContent || f.status.Revision != 4 || f.status.Errors["api"] != "boom" {
		t.Fatalf("status post = %d, stored %+v", rec.Code, f.status)
	}
}

// I6: an agent ahead of the server (DB reset or restored) gets 409, and the
// server's next revision lands above the agent's so deploys resume.
func TestAgentAheadOfServerGets409AndRevisionsJump(t *testing.T) {
	f := newFake()
	h := New(f, nil)
	if rec := do(t, h, "PUT", "/v1/plan", "owner-t", validBody); rec.Code != http.StatusCreated {
		t.Fatalf("put = %d", rec.Code)
	}
	rec := do(t, h, "GET", "/v1/agent/plan?after=40&wait=0", "agent-t", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("agent ahead: status %d, want 409", rec.Code)
	}
	rec = do(t, h, "PUT", "/v1/plan", "owner-t", validBody)
	if !strings.Contains(rec.Body.String(), `"revision":41`) {
		t.Fatalf("next revision not above the agent's: %s", rec.Body)
	}
	if rec := do(t, h, "GET", "/v1/agent/plan?after=40&wait=0", "agent-t", ""); rec.Code != http.StatusOK {
		t.Fatalf("agent did not get the new plan: %d", rec.Code)
	}
}

func TestAgentEventsAreIdempotent(t *testing.T) {
	f := newFake()
	h := New(f, nil)
	body := `[{"id":"demo-web-r2-1","service":"demo-web","release":"r2","kind":"release.started","message":"m","at":"2026-12-04T10:00:00Z"},
	          {"id":"demo-web-r2-2","service":"demo-web","release":"r2","kind":"release.step","message":"m","numbers":{"weight":5},"at":"2026-12-04T10:00:01Z"}]`
	for i := 0; i < 2; i++ {
		if rec := do(t, h, "POST", "/v1/agent/events", "agent-t", body); rec.Code != http.StatusNoContent {
			t.Fatalf("post %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	if len(f.events) != 2 {
		t.Fatalf("stored %d events, want 2 (duplicates ignored)", len(f.events))
	}
	if rec := do(t, h, "POST", "/v1/agent/events", "owner-t", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("owner token posted agent events: %d", rec.Code)
	}
	if rec := do(t, h, "POST", "/v1/agent/events", "agent-t", `[{"id":""}]`); rec.Code != http.StatusBadRequest {
		t.Fatalf("event without id: %d", rec.Code)
	}
}

type notified struct {
	mu  sync.Mutex
	ids []string
}

func (n *notified) Notify(evs []release.Event) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, e := range evs {
		n.ids = append(n.ids, e.ID)
	}
}

func TestAgentEventsNotifyOnce(t *testing.T) {
	n := &notified{}
	h := NewWith(Config{Store: newFake(), Notifier: n})
	body := `[{"id":"demo-web-r2-6","service":"demo-web","release":"r2","kind":"release.rolled_back","message":"m","at":"2026-12-04T10:00:00Z"}]`
	for range 3 { // the agent retries a delivery whose reply it lost
		if rec := do(t, h, "POST", "/v1/agent/events", "agent-t", body); rec.Code != http.StatusNoContent {
			t.Fatalf("post: %d", rec.Code)
		}
	}
	if len(n.ids) != 1 {
		t.Fatalf("notified %v, want the event once", n.ids)
	}
}

func TestPromotionRunsAfterPromotionHook(t *testing.T) {
	ran := make(chan struct{}, 4)
	h := NewWith(Config{Store: newFake(), AfterPromotion: func(context.Context) { ran <- struct{}{} }})
	post := func(id, kind string) {
		body := `[{"id":"` + id + `","service":"demo-web","release":"r2","kind":"` + kind + `","message":"m","at":"2026-12-04T10:00:00Z"}]`
		if rec := do(t, h, "POST", "/v1/agent/events", "agent-t", body); rec.Code != http.StatusNoContent {
			t.Fatalf("post: %d", rec.Code)
		}
	}
	post("e1", "release.step")
	post("e2", "release.promoted")
	post("e2", "release.promoted") // retried delivery: not fresh
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("hook not run after a promotion")
	}
	time.Sleep(50 * time.Millisecond)
	if len(ran) != 0 {
		t.Fatalf("hook ran %d extra times", len(ran))
	}
}

// /healthz pings the database: a server that cannot reach Postgres is not
// healthy (the self-deploy keeper relies on it).
func TestHealthzPingsTheDatabase(t *testing.T) {
	f := newFake()
	rec := do(t, New(f, nil), "GET", "/healthz", "", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"db":"ok"`) {
		t.Fatalf("up: %d %s", rec.Code, rec.Body)
	}
	f.dbDown = true
	rec = do(t, New(f, nil), "GET", "/healthz", "", "")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("db down: %d %s", rec.Code, rec.Body)
	}
}

// The agent asks which version the server runs, to upgrade itself to it.
func TestVersionForTheAgent(t *testing.T) {
	f := newFake()
	f.tokens["agent-tok"] = "agent"
	rec := do(t, New(f, nil), "GET", "/v1/version", "agent-tok", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"version":"dev"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := do(t, New(f, nil), "GET", "/v1/version", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
}

// The self-deploy keeper asks a new server whether it knows the agent's
// token: a server on an empty or wrong database does not.
func TestWhoamiForTheAgent(t *testing.T) {
	f := newFake()
	f.tokens["agent-tok"] = "agent"
	if rec := do(t, New(f, nil), "GET", "/v1/whoami", "agent-tok", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"kind":"agent"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := do(t, New(f, nil), "GET", "/v1/whoami", "stranger", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token: %d", rec.Code)
	}
}

// publishFails fails the plan publish (through LatestRevision) while fail is set.
type publishFails struct {
	*fakeStore
	fail atomic.Bool
}

func (p *publishFails) LatestRevision(ctx context.Context) (int64, error) {
	if p.fail.Load() {
		return 0, errors.New("database restarting")
	}
	return p.fakeStore.LatestRevision(ctx)
}

type nilModel struct{ Model }

// A finished release whose plan cannot be republished answers 500, so the
// agent redelivers and the publish is tried again (the events are not new).
func TestFailedPublishAfterEventsIsRetried(t *testing.T) {
	st := &publishFails{fakeStore: newFake()}
	st.fail.Store(true)
	h := NewWith(Config{Store: st, Model: nilModel{}})
	body := `[{"id":"demo-web-r2-9","service":"demo-web","release":"r2","kind":"release.promoted","message":"m","at":"2026-12-04T10:00:00Z"}]`
	if rec := do(t, h, "POST", "/v1/agent/events", "agent-t", body); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed publish answered %d", rec.Code)
	}
}
