package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestRunAndRunsCommands(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusCreated, `{"id":"p1"}`)
	out, err := run(t, "run", "shop/web", "--ref", "main", "--repo", "/srv/git/shop", "--server", srv.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	if want := `POST /v1/projects/shop/services/web/runs Bearer t {"ref":"main","repo":"/srv/git/shop"}`; rc.reqs[0] != want || !strings.Contains(out, "p1") {
		t.Fatalf("requests %q, output %q", rc.reqs, out)
	}
	if _, err := run(t, "run", "shop/web", "--server", srv.URL, "--token", "t"); err == nil {
		t.Fatal("run without --ref accepted")
	}

	var lr recorder
	ls := lr.server(t, http.StatusOK, `[{"id":"p2","project":"shop","service":"web","trigger":"push","ref":"main","sha":"abcdef1234567",
		"status":"failed","created_at":"2026-12-04T10:00:00Z"}]`)
	out, err = run(t, "runs", "--project", "shop", "--server", ls.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"p2", "shop/web", "push", "abcdef1", "failed"} {
		if !strings.Contains(out, s) {
			t.Fatalf("runs output lacks %q:\n%s", s, out)
		}
	}
	if !strings.HasPrefix(lr.reqs[0], "GET /v1/runs?project=shop ") {
		t.Fatalf("requests %q", lr.reqs)
	}
}

// TestLogsFollowStopsWhenRunEnds: output is printed once, in order, with its
// step; the command ends when the run does and fails if the run failed.
func TestLogsFollowStopsWhenRunEnds(t *testing.T) {
	var mu sync.Mutex
	statusCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/runs/p1/logs" && r.URL.Query().Get("after") == "0":
			_, _ = w.Write([]byte(`[{"seq":4,"step":"checkout","data":"Y2hlY2tlZCBvdXQK"}]`)) // "checked out\n"
		case r.URL.Path == "/v1/runs/p1/logs" && r.URL.Query().Get("after") == "4" && statusCalls >= 1:
			_, _ = w.Write([]byte(`[{"seq":9,"step":"test","data":"MSB0ZXN0IGZhaWxlZAo="}]`)) // "1 test failed\n"
		case r.URL.Path == "/v1/runs/p1/logs":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/v1/runs/p1":
			statusCalls++
			st := "running"
			if statusCalls >= 2 {
				st = "failed"
			}
			_, _ = w.Write([]byte(`{"id":"p1","status":"` + st + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	out, err := run(t, "logs", "p1", "--follow", "--poll", "10ms", "--server", srv.URL, "--token", "t")
	if err == nil || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("err = %v", err)
	}
	if out != "[checkout] checked out\n[test] 1 test failed\n" {
		t.Fatalf("output %q", out)
	}
}
