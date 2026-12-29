package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// fakeGH is GitHub's API as the reporter uses it, recording each call.
type fakeGH struct {
	mu       sync.Mutex
	calls    []string
	bodies   []map[string]any
	comments []map[string]any
	fail     bool
	nextID   int64
}

func (f *fakeGH) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/app/installations/7/access_tokens" {
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":"ghs_x","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
			return
		}
		if r.Header.Get("Authorization") != "token ghs_x" {
			t.Errorf("%s %s without the installation token", r.Method, r.URL.Path)
		}
		if f.fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.bodies = append(f.bodies, body)
		f.nextID++
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/comments"):
			_ = json.NewEncoder(w).Encode(f.comments)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/comments"):
			f.comments = append(f.comments, map[string]any{"id": f.nextID, "body": body["body"], "performed_via_github_app": map[string]any{"id": 42}})
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":%d}`, f.nextID)
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":%d}`, f.nextID)
		}
	})
}

func (f *fakeGH) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, "\n")
}

type fakeLogs struct{ chunks []db.RunLogChunk }

func (f fakeLogs) RunLogs(_ context.Context, _ string, after int64) ([]db.RunLogChunk, error) {
	var out []db.RunLogChunk
	for _, c := range f.chunks {
		if c.Seq > after {
			out = append(out, c)
		}
	}
	return out, nil
}

type memDeployments struct {
	mu sync.Mutex
	m  map[string][3]any
}

func (m *memDeployments) PutDeployment(_ context.Context, rel, repo string, inst, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m[rel] = [3]any{repo, inst, id}
	return nil
}

func (m *memDeployments) Deployment(_ context.Context, rel string) (string, int64, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.m[rel]
	if !ok {
		return "", 0, 0, db.ErrNotFound
	}
	return d[0].(string), d[1].(int64), d[2].(int64), nil
}

type memFeed struct {
	mu  sync.Mutex
	evs []release.Event
}

func (f *memFeed) RecordEvents(_ context.Context, evs []release.Event) ([]release.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evs = append(f.evs, evs...)
	return evs, nil
}

func newReporter(t *testing.T, gh *fakeGH, logs fakeLogs) (*Reporter, *memFeed) {
	srv := httptest.NewServer(gh.handler(t))
	t.Cleanup(srv.Close)
	feed := &memFeed{}
	return &Reporter{Apps: Static(&App{ID: 42, Key: testKey, API: srv.URL}), Logs: logs, Feed: feed,
		Deployments: &memDeployments{m: map[string][3]any{}}, Attempts: 3, Backoff: time.Millisecond}, feed
}

var ghRun = pipeline.Run{ID: "p1", SHA: sha, Request: pipeline.Request{Project: "shop", Service: "web", Repo: "acme/shop", Installation: 7, Branch: "main"}}

func TestCheckRunLifecycle(t *testing.T) {
	var chunks []db.RunLogChunk
	for i := 1; i <= 60; i++ {
		chunks = append(chunks, db.RunLogChunk{Seq: int64(i), Step: "test", Data: []byte(fmt.Sprintf("line %d\n", i))})
	}
	gh := &fakeGH{}
	r, _ := newReporter(t, gh, fakeLogs{chunks})
	r.StepChanged(ghRun, pipeline.StepCheckout, pipeline.StatusRunning) // not a check
	r.StepChanged(ghRun, pipeline.StepTest, pipeline.StatusRunning)
	r.StepChanged(ghRun, pipeline.StepTest, pipeline.StatusFailed)
	r.StepChanged(ghRun, pipeline.StepBuild, pipeline.StatusSkipped)
	local := ghRun
	local.Repo = "/srv/git/shop" // not on GitHub: nothing to report
	r.StepChanged(local, pipeline.StepTest, pipeline.StatusRunning)
	r.Close()

	want := "POST /repos/acme/shop/check-runs\nPATCH /repos/acme/shop/check-runs/1\nPOST /repos/acme/shop/check-runs"
	if got := gh.log(); got != want {
		t.Fatalf("calls\n%s\nwant\n%s", got, want)
	}
	if b := gh.bodies[0]; b["name"] != "zyphron/test" || b["head_sha"] != sha || b["status"] != "in_progress" || b["external_id"] != "p1" {
		t.Fatalf("create %v", b)
	}
	done := gh.bodies[1]
	out, _ := done["output"].(map[string]any)
	summary, _ := out["summary"].(string)
	if done["status"] != "completed" || done["conclusion"] != "failure" || !strings.Contains(summary, "line 60") ||
		!strings.Contains(summary, "line 11\n") || strings.Contains(summary, "line 10\n") || !strings.Contains(summary, "zyphron logs p1") {
		t.Fatalf("complete %v", done)
	}
	if b := gh.bodies[2]; b["name"] != "zyphron/build" || b["status"] != "completed" || b["conclusion"] != "skipped" {
		t.Fatalf("skipped build %v", b)
	}
}

func TestDeploymentStatusFollowsRollback(t *testing.T) {
	gh := &fakeGH{}
	r, _ := newReporter(t, gh, fakeLogs{})
	r.Released(ghRun, "r1")
	r.Notify([]release.Event{
		{Release: "r1", Kind: release.KindStep, Message: "25%"},
		{Release: "r1", Kind: release.KindRolledBack, Message: "5xx rate 12.0% over the 5.0% limit"},
		{Release: "r-other", Kind: release.KindPromoted}, // not deployed through GitHub
	})
	r.Close()
	want := "POST /repos/acme/shop/deployments\nPOST /repos/acme/shop/deployments/1/statuses\nPOST /repos/acme/shop/deployments/1/statuses"
	if got := gh.log(); got != want {
		t.Fatalf("calls\n%s\nwant\n%s", got, want)
	}
	if b := gh.bodies[0]; b["ref"] != sha || b["environment"] != "production" || b["auto_merge"] != false || b["production_environment"] != true {
		t.Fatalf("deployment %v", b)
	}
	if b := gh.bodies[1]; b["state"] != "in_progress" {
		t.Fatalf("first status %v", b)
	}
	if b := gh.bodies[2]; b["state"] != "failure" || b["description"] != "5xx rate 12.0% over the 5.0% limit" {
		t.Fatalf("rollback status %v", b)
	}
}

func TestPreviewCommentEditedNotDuplicated(t *testing.T) {
	gh := &fakeGH{comments: []map[string]any{
		// Someone quoting the marker is not the app's comment.
		{"id": 900, "body": "<!-- zyphron-preview --> copied", "performed_via_github_app": nil},
	}}
	r, _ := newReporter(t, gh, fakeLogs{})
	pr := ghRun
	pr.PR, pr.Branch = 12, "pr-12"
	r.Previewed(pr, "rp1", "https://pr-12-shop.example.test")
	pr.SHA = strings.Repeat("4", 40)
	r.Previewed(pr, "rp2", "https://pr-12-shop.example.test")
	r.Close()
	var posts, patches int
	for i, c := range strings.Split(gh.log(), "\n") {
		switch c {
		case "POST /repos/acme/shop/issues/12/comments":
			posts++
		case "PATCH /repos/acme/shop/issues/comments/" + fmt.Sprint(gh.comments[1]["id"]):
			patches++
			if body, _ := gh.bodies[i]["body"].(string); !strings.Contains(body, "https://pr-12-shop.example.test") || !strings.Contains(body, "4444444") {
				t.Fatalf("edited comment %q", body)
			}
		case "PATCH /repos/acme/shop/issues/comments/900":
			t.Fatal("edited someone else's comment")
		}
	}
	if posts != 1 || patches != 1 {
		t.Fatalf("posts %d, patches %d\n%s", posts, patches, gh.log())
	}
	if !strings.Contains(gh.log(), "POST /repos/acme/shop/deployments") {
		t.Fatalf("no pr deployment:\n%s", gh.log())
	}
	for i, c := range strings.Split(gh.log(), "\n") {
		if c == "POST /repos/acme/shop/deployments" && (gh.bodies[i]["environment"] != "pr-12" || gh.bodies[i]["transient_environment"] != true) {
			t.Fatalf("pr deployment %v", gh.bodies[i])
		}
	}
}

func TestStatusFailureDoesNotFailRun(t *testing.T) {
	gh := &fakeGH{fail: true}
	r, feed := newReporter(t, gh, fakeLogs{})
	start := time.Now()
	r.StepChanged(ghRun, pipeline.StepTest, pipeline.StatusRunning)
	r.Released(ghRun, "r1")
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("reporting held up the run")
	}
	r.Close()
	feed.mu.Lock()
	defer feed.mu.Unlock()
	if len(feed.evs) != 2 || feed.evs[0].Kind != KindReportFailed || feed.evs[0].Service != "shop-web" ||
		!strings.Contains(feed.evs[0].Message, "502") || feed.evs[0].ID == feed.evs[1].ID {
		t.Fatalf("feed %+v", feed.evs)
	}
}

// A run cut off by a server restart fails its open check with the reason
// (its check ids died with the old process: a completed check replaces it).
func TestInterruptedRunFailsItsChecks(t *testing.T) {
	gh := &fakeGH{}
	r, _ := newReporter(t, gh, fakeLogs{})
	r.StepChanged(ghRun, pipeline.StepTest, pipeline.StatusInterrupted)
	r.StepChanged(ghRun, pipeline.StepBuild, pipeline.StatusSkipped)
	r.Close()
	if got := gh.log(); got != "POST /repos/acme/shop/check-runs\nPOST /repos/acme/shop/check-runs" {
		t.Fatalf("calls\n%s", got)
	}
	test := gh.bodies[0]
	out, _ := test["output"].(map[string]any)
	if test["name"] != "zyphron/test" || test["conclusion"] != "failure" || !strings.Contains(fmt.Sprint(out["summary"]), "restarted") {
		t.Fatalf("interrupted check %v", test)
	}
}

// A preview is a Deployment in progress until its release is ready: an app
// that crashes on boot shows as a failed preview, not a green one.
func TestPreviewDeploymentFollowsItsRelease(t *testing.T) {
	gh := &fakeGH{}
	r, _ := newReporter(t, gh, fakeLogs{})
	pr := ghRun
	pr.PR, pr.Branch = 12, "pr-12"
	r.Previewed(pr, "rp1", "https://pr-12-shop.example.test")
	r.Notify([]release.Event{{Release: "rp1", Kind: release.KindFailed, Message: "replica 1 exited (code 1)"}})
	r.Close()
	var states []any
	for i, c := range strings.Split(gh.log(), "\n") {
		if strings.HasSuffix(c, "/statuses") {
			states = append(states, gh.bodies[i]["state"])
			if gh.bodies[i]["environment_url"] != nil && gh.bodies[i]["environment_url"] != "https://pr-12-shop.example.test" {
				t.Fatalf("status %v", gh.bodies[i])
			}
		}
	}
	if len(states) != 2 || states[0] != "in_progress" || states[1] != "failure" {
		t.Fatalf("preview deployment states %v\n%s", states, gh.log())
	}
}

// Shutting down during a GitHub outage does not wait out every report's
// retries: what is queued gets one more try, within a bound.
func TestCloseDoesNotWaitOutRetries(t *testing.T) {
	r := &Reporter{Backoff: time.Second, Attempts: 5}
	var tries atomic.Int32
	failing := func(context.Context) error {
		tries.Add(1)
		return &APIError{Status: http.StatusBadGateway}
	}
	for range 3 {
		r.enqueue(task{what: "a check", do: failing})
	}
	time.Sleep(50 * time.Millisecond) // the first report is retrying
	start := time.Now()
	r.Close()
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close took %s", d)
	}
	if n := tries.Load(); n < 3 {
		t.Fatalf("%d tries: queued reports were not tried", n)
	}
}

// pagedLogs gives a step's output a few chunks at a time, as the database does.
type pagedLogs struct{ chunks int }

func (p pagedLogs) RunLogs(_ context.Context, _ string, after int64) ([]db.RunLogChunk, error) {
	var out []db.RunLogChunk
	for i := after + 1; i <= int64(p.chunks) && len(out) < 100; i++ {
		out = append(out, db.RunLogChunk{Seq: i, Step: "test", Data: []byte(fmt.Sprintf("line %d %s\n", i, strings.Repeat("x", 1000)))})
	}
	return out, nil
}

// However much a step wrote, the check shows its last lines.
func TestTailOfALongStep(t *testing.T) {
	const chunks = 6000 // the last pages used to be left out
	lines := strings.Split((&Reporter{Logs: pagedLogs{chunks}}).tail(t.Context(), "p1", "test", 50), "\n")
	if len(lines) != 50 || !strings.HasPrefix(lines[49], "line 6000 ") || !strings.HasPrefix(lines[0], "line 5951 ") {
		t.Fatalf("%d lines, from %.20q to %.20q", len(lines), lines[0], lines[len(lines)-1])
	}
}
