package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

var at = time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

func rollback() release.Event {
	return release.Event{ID: "demo-web-r2-6", Service: "demo-web", Release: "r2", Kind: release.KindRolledBack,
		Message: "candidate 5xx 4.0% > limit 1.0%", At: at.Add(5 * time.Minute),
		Numbers: map[string]float64{"candidate_error_rate": 0.04, "candidate_p95_ms": 820, "candidate_requests": 250, "weight": 25}}
}

func TestRenderRollbackShowsNumbers(t *testing.T) {
	timeline := []release.Event{
		{Kind: release.KindStarted, Message: "releasing r2 (web:2) over r1", At: at},
		{Kind: release.KindStep, Message: "canary: 5% to r2", At: at.Add(time.Minute)},
		{Kind: release.KindStep, Message: "canary: 25% to r2", At: at.Add(3 * time.Minute)},
		rollback(),
	}
	m := Render(rollback(), timeline)
	for _, s := range []string{"demo-web", "r2", "rolled back"} {
		if !strings.Contains(m.Subject, s) {
			t.Fatalf("subject %q lacks %q", m.Subject, s)
		}
	}
	for _, s := range []string{"candidate 5xx 4.0% > limit 1.0%", "candidate_error_rate", "4.00%", "820 ms", "250",
		"10:00:00", "releasing r2 (web:2) over r1", "10:03:00", "canary: 25% to r2"} {
		if !strings.Contains(m.Text, s) {
			t.Fatalf("body lacks %q:\n%s", s, m.Text)
		}
	}
}

func TestResendRequest(t *testing.T) {
	var got struct {
		auth, idem string
		body       map[string]any
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/emails" {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		got.auth = r.Header.Get("Authorization")
		got.idem = r.Header.Get("Idempotency-Key")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got.body)
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer srv.Close()
	key := filepath.Join(t.TempDir(), "resend.key")
	_ = os.WriteFile(key, []byte("re_test_123\n"), 0o600)
	r := &Resend{KeyFile: key, BaseURL: srv.URL}
	err := r.Send(context.Background(), Message{ID: "demo-web-r2-7", From: "Zyphron <ops@zyphron.test>", To: []string{"owner@example.com"}, Subject: "s", Text: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if got.auth != "Bearer re_test_123" {
		t.Fatalf("auth = %q", got.auth)
	}
	// A retry after a lost reply must not send the email twice.
	if got.idem != "demo-web-r2-7" {
		t.Fatalf("Idempotency-Key = %q", got.idem)
	}
	if got.body["from"] != "Zyphron <ops@zyphron.test>" || got.body["subject"] != "s" || got.body["text"] != "t" {
		t.Fatalf("body = %v", got.body)
	}
	if to, _ := got.body["to"].([]any); len(to) != 1 || to[0] != "owner@example.com" {
		t.Fatalf("to = %v", got.body["to"])
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"domain not verified"}`, http.StatusForbidden)
	}))
	defer bad.Close()
	r.BaseURL = bad.URL
	if err := r.Send(context.Background(), Message{To: []string{"a@b"}}); err == nil || !strings.Contains(err.Error(), "domain not verified") ||
		!errors.Is(err, ErrPermanent) {
		t.Fatalf("want Resend's reason, permanent, got %v", err)
	}
	busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer busy.Close()
	r.BaseURL = busy.URL
	if err := r.Send(context.Background(), Message{To: []string{"a@b"}}); err == nil || errors.Is(err, ErrPermanent) {
		t.Fatalf("429 should be retried: %v", err)
	}
}

type fakeMailer struct {
	mu        sync.Mutex
	sent      []Message
	fails     int // fail this many sends first
	permanent bool
	tries     int
}

func (f *fakeMailer) Send(_ context.Context, m Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tries++
	if f.permanent {
		return Permanent(errors.New("resend: 403: domain not verified"))
	}
	if f.fails > 0 {
		f.fails--
		return errors.New("smtp: 451 try later")
	}
	f.sent = append(f.sent, m)
	return nil
}

func (f *fakeMailer) subjects() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.sent {
		out = append(out, m.Subject)
	}
	return out
}

type fakeFeed struct {
	mu  sync.Mutex
	got []release.Event
}

func (f *fakeFeed) RecordEvents(_ context.Context, evs []release.Event) ([]release.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, evs...)
	return evs, nil
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func run(t *testing.T, n *Notifier) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func TestOnlyStateChangesEmail(t *testing.T) {
	m := &fakeMailer{}
	n := &Notifier{Mailer: m, From: "ops@zyphron.test", To: []string{"owner@example.com"}, Backoff: []time.Duration{time.Millisecond}}
	run(t, n)
	ev := func(kind, rel string) release.Event {
		return release.Event{ID: kind + rel, Service: "demo-web", Release: rel, Kind: kind, At: at}
	}
	n.Notify([]release.Event{
		ev(release.KindStarted, "r2"), ev(release.KindStep, "r2"), ev(release.KindStep, "r2"), ev(release.KindLowTraffic, "r2"),
		ev(release.KindPaused, "r2"), ev(release.KindResumed, "r2"), ev(release.KindStableUnhealthy, "r2"),
		ev(release.KindRolledBack, "r2"), ev(release.KindPromoted, "r3"), ev(release.KindFailed, "r4"),
	})
	waitFor(t, "four emails", func() bool { return len(m.subjects()) == 4 })
	time.Sleep(20 * time.Millisecond)
	got := m.subjects()
	if len(got) != 4 || !strings.Contains(got[0], "stable") || !strings.Contains(got[1], "rolled back") ||
		!strings.Contains(got[2], "promoted") || !strings.Contains(got[3], "failed") {
		t.Fatalf("emails = %q", got)
	}
	for _, msg := range m.sent {
		if msg.From != "ops@zyphron.test" || len(msg.To) != 1 {
			t.Fatalf("addressing: %+v", msg)
		}
	}

	// Promotion emails can be turned off.
	quiet := &fakeMailer{}
	q := &Notifier{Mailer: quiet, To: []string{"o@e"}, Kinds: []string{release.KindRolledBack, release.KindFailed, "incident.*"}}
	run(t, q)
	q.Notify([]release.Event{ev(release.KindPromoted, "r5"), ev(release.KindRolledBack, "r6")})
	waitFor(t, "one email", func() bool { return len(quiet.subjects()) == 1 })
	time.Sleep(20 * time.Millisecond)
	if got := quiet.subjects(); len(got) != 1 || !strings.Contains(got[0], "rolled back") {
		t.Fatalf("emails = %q", got)
	}
}

func TestDeliveryRetriesAndRecordsFailure(t *testing.T) {
	m := &fakeMailer{fails: 2}
	feed := &fakeFeed{}
	n := &Notifier{Mailer: m, To: []string{"o@e"}, Feed: feed, Backoff: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}}
	run(t, n)
	n.Notify([]release.Event{rollback()})
	waitFor(t, "delivery after retries", func() bool { return len(m.subjects()) == 1 })

	dead := &fakeMailer{fails: 1 << 30}
	feed2 := &fakeFeed{}
	d := &Notifier{Mailer: dead, To: []string{"o@e"}, Feed: feed2, Backoff: []time.Duration{time.Millisecond, time.Millisecond}}
	run(t, d)
	d.Notify([]release.Event{rollback()})
	waitFor(t, "failure in the feed", func() bool {
		feed2.mu.Lock()
		defer feed2.mu.Unlock()
		return len(feed2.got) == 1
	})
	f := feed2.got[0]
	if f.Kind != KindEmailFailed || f.Service != "demo-web" || f.Release != "r2" || !strings.Contains(f.Message, "451 try later") ||
		f.ID == rollback().ID {
		t.Fatalf("failure event = %+v", f)
	}
}

// An error that will not change (a rejected sender) is not retried.
func TestPermanentFailureNotRetried(t *testing.T) {
	m := &fakeMailer{permanent: true}
	feed := &fakeFeed{}
	n := &Notifier{Mailer: m, To: []string{"o@e"}, Feed: feed, Backoff: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}}
	run(t, n)
	n.Notify([]release.Event{rollback()})
	waitFor(t, "failure in the feed", func() bool {
		feed.mu.Lock()
		defer feed.mu.Unlock()
		return len(feed.got) == 1
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tries != 1 {
		t.Fatalf("tried %d times", m.tries)
	}
}

// A custom domain that stops being served is worth an email; its verification
// and first failure are feed-only.
func TestDomainUnroutedEmailsByDefault(t *testing.T) {
	n := &Notifier{}
	if !n.Emails("domain.unrouted") || n.Emails("domain.verified") || n.Emails("domain.failing") {
		t.Fatal("default kinds: domain.unrouted should email, verified and failing should not")
	}
}

// A raised memory limit and an OOM incident are both decisions worth an email.
func TestResourceDecisionsEmailByDefault(t *testing.T) {
	n := &Notifier{}
	if !n.Emails("resource.raised") || !n.Emails("incident.oom") {
		t.Fatal("resource.raised and incident.oom should email by default")
	}
}

// Disk, memory and CPU pressure on the host, and its end, are emailed (spec 7.11).
func TestHostPressureEmailsByDefault(t *testing.T) {
	n := &Notifier{}
	for _, k := range []string{"host.memory_low", "host.disk_low.resolved", "host.cpu_pressure"} {
		if !n.Emails(k) {
			t.Fatalf("%s does not email", k)
		}
	}
}

// A certificate near or past its end is emailed.
func TestCertificateEventsEmailByDefault(t *testing.T) {
	n := &Notifier{}
	if !n.Emails("cert.expiring") || !n.Emails("cert.expired") || !n.Emails("incident.agent_silent.resolved") {
		t.Fatal("cert.* and incident resolutions should email")
	}
}

// An event the agent already emailed (the self-deploy keeper's revert, sent
// directly because the server may be the broken one) is not emailed again.
func TestAlreadyNotifiedNotEmailedAgain(t *testing.T) {
	m := &fakeMailer{}
	n := &Notifier{Mailer: m, From: "ops@zyphron.test", To: []string{"owner@example.com"}}
	run(t, n)
	n.Notify([]release.Event{
		{ID: "a", Service: "zyphron-server", Release: "r2", Kind: release.KindRolledBack, At: at, Notified: true},
		{ID: "b", Service: "demo-web", Release: "r3", Kind: release.KindFailed, At: at},
	})
	waitFor(t, "one email", func() bool { return len(m.subjects()) == 1 })
	time.Sleep(20 * time.Millisecond)
	if got := m.subjects(); len(got) != 1 || !strings.Contains(got[0], "demo-web") {
		t.Fatalf("emails = %q", got)
	}
}

// stuckMailer blocks every email whose subject names stuck until released.
type stuckMailer struct {
	mu      sync.Mutex
	stuck   string
	release chan struct{}
	sent    []string
}

func (s *stuckMailer) Send(ctx context.Context, m Message) error {
	if strings.Contains(m.Subject, s.stuck) {
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, m.ID)
	return nil
}

func (s *stuckMailer) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

// An email that hangs (a slow mail server, retries) holds up only its own
// service's emails, which still go out in order.
func TestStuckEmailDoesNotHoldUpOtherServices(t *testing.T) {
	m := &stuckMailer{stuck: "shop-api", release: make(chan struct{})}
	n := &Notifier{Mailer: m, To: []string{"o@e"}}
	run(t, n)
	ev := func(id, service string) release.Event {
		return release.Event{ID: id, Service: service, Release: "r2", Kind: release.KindRolledBack, Message: "m", At: at}
	}
	n.Notify([]release.Event{ev("api-1", "shop-api"), ev("api-2", "shop-api"), ev("web-1", "demo-web")})
	waitFor(t, "the other service's email", func() bool { return slices.Contains(m.got(), "web-1") })
	if slices.Contains(m.got(), "api-2") {
		t.Fatal("an email overtook the stuck one of its own service")
	}
	close(m.release)
	waitFor(t, "the stuck service's emails", func() bool { return len(m.got()) == 3 })
	if got := m.got(); !slices.Equal(got[1:], []string{"api-1", "api-2"}) {
		t.Fatalf("order %v", got)
	}
}
