package metrics

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func lines(t *testing.T) [][]byte {
	t.Helper()
	b, err := os.ReadFile("testdata/caddy-2.11-access.log")
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Split(bytes.TrimSpace(b), []byte("\n"))
}

func TestParseCaddyLine(t *testing.T) {
	l := lines(t)
	s, ok := Parse(l[0])
	if !ok {
		t.Fatal("real 200 line not parsed")
	}
	if s.Upstream != "zy-cap-web:80" || s.Status != 200 || s.Duration != 3245833*time.Nanosecond {
		t.Fatalf("sample = %+v", s)
	}
	if want := time.Unix(1796334974, 491739700); s.At.Sub(want).Abs() > time.Microsecond {
		t.Fatalf("At = %s, want %s", s.At, want)
	}
	s, ok = Parse(l[1])
	if !ok || s.Status != 502 || s.Duration < 5*time.Second {
		t.Fatalf("502 line = %+v ok=%v", s, ok)
	}
}

// Caddy logs a websocket when it is closed, with the time it was open: a request
// like any other, but not a slow answer.
func TestStreamsAreNoSlowAnswers(t *testing.T) {
	w := NewWindow(time.Hour)
	now := float64(time.Now().Unix())
	for _, l := range []string{
		`{"ts":%f,"status":200,"duration":0.02,"upstream":"web:80","resp_headers":{"Content-Type":["text/html"]}}`,
		`{"ts":%f,"status":101,"duration":900,"upstream":"web:80","resp_headers":{"Upgrade":["websocket"]}}`,
		`{"ts":%f,"status":200,"duration":60,"upstream":"web:80","resp_headers":{"Content-Type":["text/event-stream; charset=utf-8"]}}`,
		`{"ts":%f,"status":101,"duration":900,"upstream":"ws:80"}`,
	} {
		s, ok := Parse(fmt.Appendf(nil, l, now))
		if !ok {
			t.Fatal(l)
		}
		w.Add(s)
	}
	if st := w.Stats([]string{"web:80"}, time.Time{}); st.Requests != 3 || st.P95 != 20*time.Millisecond {
		t.Fatalf("%+v", st)
	}
	if st := w.Stats([]string{"ws:80"}, time.Time{}); st.Requests != 1 || st.P95 != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestSkipsLinesWithoutUpstream(t *testing.T) {
	if s, ok := Parse(lines(t)[2]); ok {
		t.Fatalf("unrouted request counted: %+v", s)
	}
	if _, ok := Parse([]byte(`{"ts":1,"status":0,"duration":0.1,"upstream":"web:80"}`)); ok {
		t.Fatal("aborted request (status 0) counted")
	}
	if _, ok := Parse([]byte(`{"ts":1,"status":200,"upstream":"web:80"}`)); ok {
		t.Fatal("line without duration counted")
	}
}

func TestSkipsMalformedJSON(t *testing.T) {
	for _, l := range []string{``, `{`, `not json`, `{"status":"two hundred","upstream":"x:1","duration":0.1,"ts":1}`} {
		if _, ok := Parse([]byte(l)); ok {
			t.Errorf("accepted %q", l)
		}
	}
}

func line(upstream string, status int) string {
	return `{"ts":1796334974.5,"status":` + strconv.Itoa(status) + `,"duration":0.01,"upstream":"` + upstream + `"}` + "\n"
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

func collect(t *testing.T, out <-chan Sample, n int) []Sample {
	t.Helper()
	var got []Sample
	deadline := time.After(3 * time.Second)
	for len(got) < n {
		select {
		case s := <-out:
			got = append(got, s)
		case <-deadline:
			t.Fatalf("got %d samples, want %d: %+v", len(got), n, got)
		}
	}
	select {
	case s := <-out:
		t.Fatalf("extra sample %+v", s)
	case <-time.After(300 * time.Millisecond):
	}
	return got
}

func TestTailFollowsRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	appendTo(t, path, line("old:80", 200)) // before the tailer starts: not read
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Sample, 100)
	errc := make(chan error, 1)
	go func() { errc <- Tail(ctx, path, out) }()
	time.Sleep(200 * time.Millisecond)

	appendTo(t, path, line("a:80", 200))
	appendTo(t, path, `{"ts":1,"status":200,"dura`) // partial line: completed below
	time.Sleep(200 * time.Millisecond)
	appendTo(t, path, `tion":0.01,"upstream":"b:80"}`+"\n")
	got := collect(t, out, 2)
	if got[0].Upstream != "a:80" || got[1].Upstream != "b:80" {
		t.Fatalf("before rotation: %+v", got)
	}

	// Caddy's roll: rename, then a new file. A line written to the old file
	// right before the rename is still seen once.
	appendTo(t, path, line("c:80", 500))
	if err := os.Rename(path, filepath.Join(dir, "access-1.log")); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, line("d:80", 200))
	appendTo(t, path, line("e:80", 200))
	got = collect(t, out, 3)
	if got[0].Upstream != "c:80" || got[1].Upstream != "d:80" || got[2].Upstream != "e:80" {
		t.Fatalf("across rotation: %+v", got)
	}

	// Truncation (copytruncate) is followed from the start.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, line("f:80", 200))
	if got := collect(t, out, 1); got[0].Upstream != "f:80" {
		t.Fatalf("after truncate: %+v", got)
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Tail returned %v", err)
	}
}

func TestTailWaitsForFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan Sample, 10)
	go func() { _ = Tail(ctx, path, out) }()
	time.Sleep(200 * time.Millisecond)
	appendTo(t, path, line("a:80", 200)) // a file created after start is read from its beginning
	if got := collect(t, out, 1); got[0].Upstream != "a:80" {
		t.Fatalf("got %+v", got)
	}
}

func TestWindowP95(t *testing.T) {
	w := NewWindow(time.Hour)
	now := time.Now()
	for i := 1; i <= 100; i++ { // 1ms..100ms
		w.Add(Sample{Upstream: "a:80", Status: 200, Duration: time.Duration(i) * time.Millisecond, At: now})
	}
	st := w.Stats([]string{"a:80"}, now.Add(-time.Minute))
	if st.Requests != 100 || st.P95 != 95*time.Millisecond || st.Errors5xx != 0 || st.ErrorRate != 0 {
		t.Fatalf("stats = %+v", st)
	}
	if st := w.Stats([]string{"nobody:80"}, now.Add(-time.Minute)); st.Requests != 0 || st.P95 != 0 {
		t.Fatalf("empty stats = %+v", st)
	}
}

func TestStatsAggregateReplicas(t *testing.T) {
	w := NewWindow(time.Minute)
	now := time.Now()
	add := func(up string, status int, at time.Time) {
		w.Add(Sample{Upstream: up, Status: status, Duration: 10 * time.Millisecond, At: at})
	}
	for i := 0; i < 50; i++ {
		add("web-r2-1:80", 200, now)
		add("web-r2-2:80", 200, now)
	}
	for i := 0; i < 5; i++ {
		add("web-r2-2:80", 503, now)
	}
	add("web-r2-1:80", 500, now.Add(-30*time.Second)) // before since: not counted
	add("web-r1-1:80", 500, now)                      // other version: not counted
	st := w.Stats([]string{"web-r2-1:80", "web-r2-2:80"}, now.Add(-10*time.Second))
	if st.Requests != 105 || st.Errors5xx != 5 {
		t.Fatalf("stats = %+v", st)
	}
	if st.ErrorRate < 0.0476 || st.ErrorRate > 0.0477 {
		t.Fatalf("error rate = %v", st.ErrorRate)
	}
	// Samples older than the window's max age are dropped.
	add("web-r2-1:80", 500, now.Add(-2*time.Minute))
	if st := w.Stats([]string{"web-r2-1:80"}, time.Time{}); st.Errors5xx != 1 {
		t.Fatalf("aged samples kept: %+v", st)
	}
}
