package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

type fakeStore struct {
	mu     sync.Mutex
	tokens map[string]string // plain -> kind
	plans  []plan.Plan
	seq    int64
	status plan.Status
	audits []string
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
func (f *fakeStore) LatestRevision(context.Context) (int64, error) {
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
