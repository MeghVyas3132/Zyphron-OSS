package cron

import (
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestMatch(t *testing.T) {
	cases := []struct {
		spec string
		when string
		want bool
	}{
		{"* * * * *", "2026-12-08 10:17", true},
		{"17 10 * * *", "2026-12-08 10:17", true},
		{"17 10 * * *", "2026-12-08 10:18", false},
		{"*/15 * * * *", "2026-12-08 10:45", true},
		{"*/15 * * * *", "2026-12-08 10:46", false},
		{"0 9-17/4 * * *", "2026-12-08 13:00", true},
		{"0 9-17/4 * * *", "2026-12-08 15:00", false},
		{"0 0 1,15 * *", "2026-12-15 00:00", true},
		{"0 0 * * 1-5", "2026-12-08 00:00", true}, // a Tuesday
		{"0 0 * * 0", "2026-12-13 00:00", true},   // Sunday as 0
		{"0 0 * * 7", "2026-12-13 00:00", true},   // and as 7
		{"0 0 * * sun", "2026-12-13 00:00", true}, // and by name
		{"0 0 1 jan *", "2027-01-01 00:00", true}, // month by name
		{"0 0 13 * 5", "2026-12-13 00:00", true},  // day of month or weekday: the 13th
		{"0 0 13 * 5", "2026-12-11 00:00", true},  // ...or a Friday
		{"0 0 13 * 5", "2026-12-12 00:00", false}, // neither
		{"0 0 * * *", "2026-12-08 00:00", true},
		{"@daily", "2026-12-08 00:00", true},
		{"@hourly", "2026-12-08 07:00", true},
		{"@hourly", "2026-12-08 07:01", false},
		{"@weekly", "2026-12-13 00:00", true},
		{"@monthly", "2026-12-01 00:00", true},
		{"@yearly", "2027-01-01 00:00", true},
	}
	for _, c := range cases {
		s, err := Parse(c.spec)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.spec, err)
			continue
		}
		if got := s.Match(at(c.when)); got != c.want {
			t.Errorf("%q at %s: %v, want %v", c.spec, c.when, got, c.want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for _, spec := range []string{"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *",
		"* * * 13 *", "* * * * 8", "*/0 * * * *", "5-1 * * * *", "a * * * *", "@reboot", "1,,2 * * * *", "-1 * * * *"} {
		if _, err := Parse(spec); err == nil {
			t.Errorf("Parse(%q) accepted", spec)
		}
	}
}
