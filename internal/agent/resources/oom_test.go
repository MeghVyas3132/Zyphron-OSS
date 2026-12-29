package resources

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

func kills(r *OOMRule, svc string, n int, every time.Duration) time.Time {
	at := t0
	for i := 0; i < n; i++ {
		r.Observe(svc, at)
		at = at.Add(every)
	}
	return at
}

func TestThirdOOMInWindowRaisesOneStep(t *testing.T) {
	r := NewOOMRule()
	at := kills(r, "shop-web", 2, time.Minute)
	if d := r.Decide("shop-web", at, 256, 1024, 4096); d.Raise != 0 || d.Incident {
		t.Fatalf("two kills: %+v", d)
	}
	r.Observe("shop-web", at)
	d := r.Decide("shop-web", at, 256, 1024, 4096)
	if d.Raise != 384 || d.Incident || !strings.Contains(d.Why, "3 times in 30m") {
		t.Fatalf("third kill: %+v", d)
	}
	// The kills that led to a decision are spent.
	if d := r.Decide("shop-web", at, 384, 1024, 4096); d.Raise != 0 || d.Incident {
		t.Fatalf("decided twice: %+v", d)
	}
}

func TestRaiseRoundsTo64(t *testing.T) {
	r := NewOOMRule()
	at := kills(r, "s", 3, time.Minute)
	if d := r.Decide("s", at, 300, 2048, 4096); d.Raise != 512 { // 450, up to a multiple of 64
		t.Fatalf("raise %d", d.Raise)
	}
	r = NewOOMRule()
	at = kills(r, "s", 3, time.Minute)
	if d := r.Decide("s", at, 900, 1000, 4096); d.Raise != 1000 { // capped at the max
		t.Fatalf("capped raise %d", d.Raise)
	}
}

func TestNoHeadroomOpensIncident(t *testing.T) {
	r := NewOOMRule()
	at := kills(r, "s", 3, time.Minute)
	d := r.Decide("s", at, 256, 1024, 100) // +128 needed, 100 free
	if d.Raise != 0 || !d.Incident || !strings.Contains(d.Why, "headroom") {
		t.Fatalf("%+v", d)
	}
}

func TestAtMaxOpensIncident(t *testing.T) {
	r := NewOOMRule()
	at := kills(r, "s", 3, time.Minute)
	d := r.Decide("s", at, 1024, 1024, 4096)
	if d.Raise != 0 || !d.Incident || !strings.Contains(d.Why, "max") {
		t.Fatalf("%+v", d)
	}
}

func TestOneRaisePerHour(t *testing.T) {
	r := NewOOMRule()
	at := kills(r, "s", 3, time.Minute)
	if d := r.Decide("s", at, 256, 2048, 4096); d.Raise != 384 {
		t.Fatalf("first %+v", d)
	}
	r.Raised("s", at)
	at = at.Add(10 * time.Minute)
	for i := 0; i < 3; i++ {
		r.Observe("s", at)
	}
	if d := r.Decide("s", at, 384, 2048, 4096); d.Raise != 0 || !d.Incident || !strings.Contains(d.Why, "raised") {
		t.Fatalf("second within the hour: %+v", d)
	}
	at = at.Add(time.Hour)
	for i := 0; i < 3; i++ {
		r.Observe("s", at)
	}
	if d := r.Decide("s", at, 384, 2048, 4096); d.Raise != 576 {
		t.Fatalf("after the cooldown: %+v", d)
	}
}

func TestOldOOMsLeaveTheWindow(t *testing.T) {
	r := NewOOMRule()
	at := kills(r, "s", 3, 16*time.Minute) // 0, 16, 32 min: the first is out of the window at 32
	if d := r.Decide("s", at.Add(-16*time.Minute), 256, 1024, 4096); d.Raise != 0 || d.Incident {
		t.Fatalf("%+v", d)
	}
	if d := r.Decide("other", at, 256, 1024, 4096); d.Raise != 0 || d.Incident {
		t.Fatalf("another service: %+v", d)
	}
}
