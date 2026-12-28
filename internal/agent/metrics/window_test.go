package metrics

import (
	"fmt"
	"testing"
	"time"
)

func clocked(maxAge time.Duration) (*Window, *time.Time) {
	w := NewWindow(maxAge)
	now := time.Unix(1_800_000_000, 0)
	w.now = func() time.Time { return now }
	return w, &now
}

// Once the window is full each request pushes an old one out. That must not
// copy the whole history every time.
func TestAddStaysCheapOnceTheWindowIsFull(t *testing.T) {
	w, now := clocked(time.Hour)
	add := func() {
		*now = now.Add(36 * time.Millisecond) // 100,000 requests an hour
		w.Add(Sample{Upstream: "web:80", Status: 200, Duration: time.Millisecond, At: *now})
	}
	for range 100_000 {
		add()
	}
	r := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			add()
		}
	})
	if r.AllocedBytesPerOp() > 1024 {
		t.Fatalf("%d bytes allocated for each request", r.AllocedBytesPerOp())
	}
	if st := w.Stats([]string{"web:80"}, time.Time{}); st.Requests < 99_990 || st.Requests > 100_010 {
		t.Fatalf("%d requests in the window, want 100,000", st.Requests)
	}
}

// Every release has containers with new names: the old ones' samples must go.
func TestRetiredUpstreamsAreForgotten(t *testing.T) {
	w, now := clocked(time.Hour)
	for r := range 50 {
		w.Add(Sample{Upstream: fmt.Sprintf("web-r%d-1:80", r), Status: 200, At: *now})
	}
	*now = now.Add(2 * time.Hour)
	w.Add(Sample{Upstream: "web-r50-1:80", Status: 200, At: *now})
	if len(w.by) != 1 {
		t.Fatalf("%d upstreams kept, want 1", len(w.by))
	}
}
