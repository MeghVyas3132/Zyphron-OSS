// Package cron parses standard five-field cron schedules (minute, hour, day
// of month, month, day of week) and the @hourly, @daily, @weekly, @monthly
// and @yearly shorthands. As in cron, when both day fields are restricted a
// day matching either runs.
package cron

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // schedules name IANA zones; minimal images have no zoneinfo
)

// Schedule is a parsed schedule.
type Schedule struct {
	minute, hour, dom, month, dow uint64 // bit i set: value i matches
	domStar, dowStar              bool
}

var shorthands = map[string]string{
	"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *",
	"@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *",
}

var monthNames = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
var dayNames = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}

// Parse reads a schedule.
func Parse(spec string) (Schedule, error) {
	spec = strings.TrimSpace(spec)
	if strings.HasPrefix(spec, "@") {
		full, ok := shorthands[spec]
		if !ok {
			return Schedule{}, fmt.Errorf("cron %q: unknown shorthand", spec)
		}
		spec = full
	}
	f := strings.Fields(spec)
	if len(f) != 5 {
		return Schedule{}, fmt.Errorf("cron %q: want five fields (minute hour day-of-month month day-of-week)", spec)
	}
	var s Schedule
	var err error
	if s.minute, err = field(f[0], 0, 59, nil); err != nil {
		return s, fmt.Errorf("cron %q: minute: %w", spec, err)
	}
	if s.hour, err = field(f[1], 0, 23, nil); err != nil {
		return s, fmt.Errorf("cron %q: hour: %w", spec, err)
	}
	if s.dom, err = field(f[2], 1, 31, nil); err != nil {
		return s, fmt.Errorf("cron %q: day of month: %w", spec, err)
	}
	if s.month, err = field(f[3], 1, 12, monthNames); err != nil {
		return s, fmt.Errorf("cron %q: month: %w", spec, err)
	}
	if s.dow, err = field(f[4], 0, 7, dayNames); err != nil {
		return s, fmt.Errorf("cron %q: day of week: %w", spec, err)
	}
	if s.dow&(1<<7) != 0 { // 7 is Sunday too
		s.dow |= 1
	}
	s.domStar, s.dowStar = f[2] == "*", f[4] == "*"
	return s, nil
}

// field parses a comma list of *, n, a-b, each optionally /step.
func field(s string, lo, hi int, names map[string]int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(s, ",") {
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepS)
			if err != nil || n < 1 {
				return 0, fmt.Errorf("bad step %q", stepS)
			}
			step = n
		}
		from, to := lo, hi
		switch {
		case rng == "*":
		case strings.Contains(rng, "-"):
			a, b, _ := strings.Cut(rng, "-")
			var err error
			if from, err = value(a, names); err != nil {
				return 0, err
			}
			if to, err = value(b, names); err != nil {
				return 0, err
			}
		default:
			v, err := value(rng, names)
			if err != nil {
				return 0, err
			}
			from, to = v, v
			if hasStep {
				to = hi
			}
		}
		if from < lo || to > hi || from > to {
			return 0, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		for v := from; v <= to; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, nil
}

func value(s string, names map[string]int) (int, error) {
	if v, ok := names[strings.ToLower(s)]; ok {
		return v, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.New("not a number: " + strconv.Quote(s))
	}
	return v, nil
}

// Due reports whether the schedule runs in the minute m where loc is. As in
// cron, a job at given hours runs once on the days the clocks change: one in
// the hour that is left out runs when that hour would have begun, and one in
// the hour that comes twice runs the first time.
func (s Schedule) Due(m time.Time, loc *time.Location) bool {
	t := m.In(loc)
	if s.hour == everyHour {
		return s.Match(t)
	}
	_, off := t.Zone()
	_, was := m.Add(-time.Minute).In(loc).Zone()
	for gone := was; gone < off; gone += 60 { // the clock goes forward now
		if s.Match(m.Add(time.Duration(gone) * time.Second).UTC()) {
			return true
		}
	}
	if !s.Match(t) {
		return false
	}
	// The clock went back within the last hours, and showed this time before.
	_, before := m.Add(-3 * time.Hour).In(loc).Zone()
	if before <= off {
		return true
	}
	_, then := m.Add(-time.Duration(before-off) * time.Second).In(loc).Zone()
	return then != before
}

const everyHour = 1<<24 - 1

// Match reports whether the schedule runs in t's minute (in t's location).
func (s Schedule) Match(t time.Time) bool {
	if s.minute&(1<<uint(t.Minute())) == 0 || s.hour&(1<<uint(t.Hour())) == 0 || s.month&(1<<uint(t.Month())) == 0 {
		return false
	}
	dom, dow := s.dom&(1<<uint(t.Day())) != 0, s.dow&(1<<uint(t.Weekday())) != 0
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dow
	case s.dowStar:
		return dom
	}
	return dom || dow
}
