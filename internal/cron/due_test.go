package cron

import (
	"testing"
	"time"
)

func TestDueWhenTheClocksChange(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	// Forward on 29 March 2026 (02:00 is 03:00), back on 25 October (03:00 is 02:00).
	for spec, want := range map[string][2]int{
		"30 2 * * *": {1, 1}, "0 2 * * *": {1, 1}, "0 3 * * *": {1, 1}, "30 1 * * *": {1, 1}, "0 12 * * *": {1, 1},
		"0 * * * *": {23, 25}, "*/30 * * * *": {46, 50}, "0 0 * * *": {1, 1}, "15 2,4 * * *": {2, 2},
	} {
		s, err := Parse(spec)
		if err != nil {
			t.Fatal(err)
		}
		for i, day := range []time.Time{time.Date(2026, 3, 29, 0, 0, 0, 0, loc), time.Date(2026, 10, 25, 0, 0, 0, 0, loc)} {
			n := 0
			for m := day; m.Before(day.AddDate(0, 0, 1)); m = m.Add(time.Minute) {
				if s.Due(m, loc) {
					n++
				}
			}
			if n != want[i] {
				t.Errorf("%q on %s: %d runs, want %d", spec, day.Format(time.DateOnly), n, want[i])
			}
		}
	}
}
