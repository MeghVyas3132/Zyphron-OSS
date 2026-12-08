package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
)

type hookStore struct {
	mu    sync.Mutex
	seen  map[string]bool
	links []Link
}

func (h *hookStore) FirstDelivery(_ context.Context, id string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.seen[id] {
		return false, nil
	}
	h.seen[id] = true
	return true, nil
}

func (h *hookStore) ForgetDelivery(_ context.Context, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.seen, id)
	return nil
}

func (h *hookStore) LinksForRepo(_ context.Context, repo string) ([]Link, error) {
	var out []Link
	for _, l := range h.links {
		if strings.EqualFold(l.Repo, repo) {
			out = append(out, l)
		}
	}
	return out, nil
}

func (h *hookStore) WebhookSecret(context.Context) ([]byte, error) { return []byte("s3cret"), nil }

type starter struct {
	mu    sync.Mutex
	reqs  []pipeline.Request
	fail  bool
	stale bool
}

func (s *starter) Start(_ context.Context, r pipeline.Request) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return "", errors.New("database down")
	}
	if s.stale {
		return "", pipeline.ErrSuperseded
	}
	s.reqs = append(s.reqs, r)
	return "p1", nil
}

type closer struct{ prs []int }

func (c *closer) ClosePR(_ context.Context, _ Link, pr int) { c.prs = append(c.prs, pr) }

func newHook() (*Webhook, *starter, *closer) {
	st, cl := &starter{}, &closer{}
	return &Webhook{Store: &hookStore{seen: map[string]bool{}, links: []Link{
		{Project: "shop", Service: "web", Repo: "acme/shop", Branch: "main"},
		{Project: "shop", Service: "worker", Repo: "acme/shop", Branch: "main"},
		{Project: "blog", Service: "web", Repo: "acme/blog", Branch: "main"},
	}}, Runs: st, PRs: cl}, st, cl
}

func sign(body string) string {
	m := hmac.New(sha256.New, []byte("s3cret"))
	m.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func deliver(h http.Handler, event, delivery, body, sig string) int {
	req := httptest.NewRequest("POST", "/api/github/webhook", strings.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-Hub-Signature-256", sig)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

const pushMain = `{"ref":"refs/heads/main","after":"1111111111111111111111111111111111111111","deleted":false,
	"repository":{"full_name":"acme/shop"},"installation":{"id":7}}`

func TestWebhookRejectsBadSignature(t *testing.T) {
	h, st, _ := newHook()
	for _, sig := range []string{"", "sha256=00", sign(pushMain + " "), "sha1=" + strings.TrimPrefix(sign(pushMain), "sha256=")} {
		if code := deliver(h, "push", "d1", pushMain, sig); code != http.StatusUnauthorized {
			t.Fatalf("signature %q: %d", sig, code)
		}
	}
	if len(st.reqs) != 0 {
		t.Fatalf("unsigned delivery started runs: %+v", st.reqs)
	}
	big := strings.Repeat("x", 26<<20)
	if code := deliver(h, "push", "d2", big, sign(big)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("26 MB body: %d", code)
	}
}

func TestWebhookDeduplicatesDelivery(t *testing.T) {
	h, st, _ := newHook()
	for range 2 {
		if code := deliver(h, "push", "same", pushMain, sign(pushMain)); code/100 != 2 {
			t.Fatalf("delivery: %d", code)
		}
	}
	if len(st.reqs) != 2 { // one delivery, two linked services
		t.Fatalf("runs %+v", st.reqs)
	}
}

// A delivery that failed to be handled is not remembered: GitHub's
// redelivery (manual or automatic) is acted on.
func TestFailedDeliveryCanBeRedelivered(t *testing.T) {
	h, st, _ := newHook()
	st.fail = true
	if code := deliver(h, "push", "d9", pushMain, sign(pushMain)); code != http.StatusInternalServerError {
		t.Fatalf("failing delivery: %d", code)
	}
	st.fail = false
	if code := deliver(h, "push", "d9", pushMain, sign(pushMain)); code != http.StatusAccepted || len(st.reqs) != 2 {
		t.Fatalf("redelivery: %d, runs %+v", code, st.reqs)
	}
}

func TestPushToDeployBranchStartsRun(t *testing.T) {
	h, st, _ := newHook()
	if code := deliver(h, "push", "d1", pushMain, sign(pushMain)); code != http.StatusAccepted {
		t.Fatalf("push: %d", code)
	}
	want := pipeline.Request{Project: "shop", Service: "web", Trigger: "push", Ref: "1111111111111111111111111111111111111111",
		Branch: "main", Repo: "acme/shop", Installation: 7}
	if len(st.reqs) != 2 || st.reqs[0] != want || st.reqs[1].Service != "worker" {
		t.Fatalf("runs %+v", st.reqs)
	}
}

func TestPushToOtherBranchIgnored(t *testing.T) {
	h, st, _ := newHook()
	for i, body := range []string{
		strings.Replace(pushMain, "refs/heads/main", "refs/heads/dev", 1),
		strings.Replace(pushMain, "refs/heads/main", "refs/tags/main", 1),
		strings.Replace(pushMain, `"deleted":false`, `"deleted":true`, 1),
		strings.Replace(pushMain, "acme/shop", "acme/other", 1),
	} {
		if code := deliver(h, "push", "d"+string(rune('a'+i)), body, sign(body)); code != http.StatusOK {
			t.Fatalf("case %d: %d", i, code)
		}
	}
	if len(st.reqs) != 0 {
		t.Fatalf("runs %+v", st.reqs)
	}
}

func TestPullRequestEvents(t *testing.T) {
	h, st, cl := newHook()
	pr := func(action, headRepo string) string {
		return `{"action":"` + action + `","number":12,"pull_request":{"head":{"sha":"2222222222222222222222222222222222222222",
			"repo":{"full_name":"` + headRepo + `"}}},"repository":{"full_name":"acme/blog"},"installation":{"id":7}}`
	}
	for i, a := range []string{"opened", "synchronize", "reopened", "labeled"} {
		b := pr(a, "acme/blog")
		_ = deliver(h, "pull_request", "pr"+string(rune('a'+i)), b, sign(b))
	}
	if len(st.reqs) != 3 || st.reqs[0].Trigger != "pr" || st.reqs[0].PR != 12 || st.reqs[0].Branch != "pr-12" ||
		st.reqs[0].Ref != "2222222222222222222222222222222222222222" {
		t.Fatalf("runs %+v", st.reqs)
	}
	fork := pr("opened", "stranger/blog")
	if code := deliver(h, "pull_request", "fork", fork, sign(fork)); code != http.StatusOK || len(st.reqs) != 3 {
		t.Fatalf("a fork's PR ran: %d %+v", code, st.reqs)
	}
	closed := pr("closed", "acme/blog")
	_ = deliver(h, "pull_request", "close", closed, sign(closed))
	if len(cl.prs) != 1 || cl.prs[0] != 12 {
		t.Fatalf("closed PRs %v", cl.prs)
	}
	if code := deliver(h, "ping", "ping", `{}`, sign(`{}`)); code != http.StatusOK {
		t.Fatalf("ping: %d", code)
	}
}

// A push older than one already run (its webhook arrived late) is not an
// error: GitHub must not redeliver it.
func TestLatePushIsAcknowledged(t *testing.T) {
	h, st, _ := newHook()
	st.stale = true
	body := `{"ref":"refs/heads/main","before":"0000000000000000000000000000000000000000","after":"1111111111111111111111111111111111111111",
	"repository":{"full_name":"acme/shop"},"installation":{"id":7}}`
	if code := deliver(h, "push", "late", body, sign(body)); code != http.StatusOK {
		t.Fatalf("late push: %d", code)
	}
}
