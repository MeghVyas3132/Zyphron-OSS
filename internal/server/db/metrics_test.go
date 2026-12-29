package db

import (
	"testing"
	"time"
)

// The oldest minute since the last roll says from where to add up again.
func TestLateMinutes(t *testing.T) {
	var l lateMinutes
	now := time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)
	if !l.take().IsZero() {
		t.Fatal("late before anything came")
	}
	for _, ago := range []time.Duration{time.Minute, 40 * time.Hour, 3 * time.Hour} {
		l.add(now.Add(-ago))
	}
	l.add(time.Time{})
	if at := l.take(); !at.Equal(now.Add(-40 * time.Hour)) {
		t.Fatalf("oldest %s", at)
	}
	if !l.take().IsZero() {
		t.Fatal("taken twice")
	}
}
