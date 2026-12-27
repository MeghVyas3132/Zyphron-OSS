package runtime

import (
	"testing"
	"time"
)

// Docker on cgroup v2 sometimes reports an OOM kill only as a die with exit
// 137. A SIGKILL Docker sent itself (stop, kill, rm -f) comes with a kill
// event first; the kernel's does not.
func TestOOMDetector(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	d := &oomDetector{}
	type ev struct {
		id, action, exit string
		want             bool
	}
	for i, e := range []ev{
		{"a", "oom", "", true},     // Docker said so
		{"a", "die", "137", false}, // the same kill, once
		{"b", "die", "137", true},  // only the exit code
		{"c", "kill", "", false},   // docker stop / rm -f
		{"c", "die", "137", false}, // its SIGKILL, not the kernel's
		{"d", "die", "0", false},   // a normal exit
		{"e", "die", "1", false},
		{"c", "die", "137", true}, // restarted and killed again, no kill event this time
	} {
		_, got := d.event(e.id, e.action, e.exit, "svc", t0.Add(time.Duration(i)*time.Second))
		if got != e.want {
			t.Fatalf("event %d %+v: got %v", i, e, got)
		}
	}
	// A kill event long before does not explain a later death.
	d.event("f", "kill", "", "svc", t0)
	if _, ok := d.event("f", "die", "137", "svc", t0.Add(10*time.Minute)); !ok {
		t.Fatal("a stale kill event hid an OOM kill")
	}
	// Docker may report the death before the OOM kill: still one kill.
	at := t0.Add(20 * time.Minute)
	if _, ok := d.event("g", "die", "137", "svc", at); !ok {
		t.Fatal("not seen")
	}
	if _, ok := d.event("g", "oom", "", "svc", at.Add(5*time.Millisecond)); ok {
		t.Fatal("one kill counted twice")
	}
	if _, ok := d.event("g", "die", "137", "svc", at.Add(3*time.Second)); !ok {
		t.Fatal("a late oom event hid the next kill")
	}
	if _, ok := d.event("g", "oom", "", "svc", at.Add(6*time.Second)); !ok {
		t.Fatal("the next kill was not seen")
	}
}
