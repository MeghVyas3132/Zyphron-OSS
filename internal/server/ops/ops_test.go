package ops

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

var t0 = time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC) // a Monday

type feed []compile.StoredEvent

func (f *feed) add(min int, service, kind, subject string, nums map[string]float64) {
	*f = append(*f, compile.StoredEvent{Seq: int64(len(*f) + 1), Event: release.Event{Service: service, Kind: kind, Subject: subject,
		Message: kind, Numbers: nums, At: t0.Add(time.Duration(min) * time.Minute)}})
}

func TestIncidents(t *testing.T) {
	var f feed
	f.add(0, "a-web", "incident.site_down.resolved", "", nil) // its start is not on record
	f.add(1, "a-web", "incident.service_down", "", nil)
	f.add(2, "a-web", "care.restarted", "", nil)
	f.add(3, "b-web", "care.restarted", "", nil)
	f.add(4, "a-web", "incident.service_down.resolved", "", nil)
	f.add(5, "a-web", "cron.failed", "x", nil)
	f.add(6, "a-web", "cron.failed", "y", nil)
	f.add(7, "a-web", "cron.failed.resolved", "x", nil)
	f.add(8, "a-web", "incident.oom", "", nil)
	f.add(9, "a-web", release.KindStableUnhealthy, "", nil)
	f.add(10, "a-web", release.KindStableRecovered, "", nil)
	got := Incidents(f)
	var kinds []string
	for _, i := range got {
		state := "open"
		if i.EndedAt != nil {
			state = Span(i.Took(t0))
		}
		kinds = append(kinds, i.Kind+" "+i.Subject+" "+state)
	}
	want := []string{release.KindStableUnhealthy + "  1m", "incident.oom  0s", "cron.failed y open", "cron.failed x 2m", "incident.service_down  3m"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("got  %q\nwant %q", kinds, want)
	}
	down := got[len(got)-1]
	if len(down.Events) != 3 || down.Events[1].Kind != "care.restarted" {
		t.Fatalf("timeline %+v", down.Events)
	}
}

func TestReport(t *testing.T) {
	var f feed
	f.add(-60*24*8, "a-web", "incident.service_down", "", nil) // still open when the week began
	f.add(60, "a-web", "incident.service_down.resolved", "", nil)
	f.add(30, "a-web", "incident.errors_high", "", nil) // overlaps it
	f.add(90, "a-web", "incident.errors_high.resolved", "", nil)
	f.add(100, "a-web", release.KindPromoted, "", nil)
	f.add(101, "host", "care.cleaned", "", map[string]float64{"images": 3, "bytes": 2 << 30})
	f.add(102, "host", "host.disk_low", "/", nil)
	f.add(60*24*8, "a-web", release.KindFailed, "", nil) // after it
	r := Build(f, nil, t0, t0.AddDate(0, 0, 7))
	if r.Promoted != 1 || r.Failed != 0 || r.Incidents != 3 || r.Images != 3 || len(r.Open) != 1 {
		t.Fatalf("%+v", r)
	}
	if i := slices.IndexFunc(r.Trouble, func(s ServiceTrouble) bool { return s.Service == "a-web" }); i < 0 || r.Trouble[i].Time != 90*time.Minute {
		t.Fatalf("trouble %+v", r.Trouble)
	}
	if s := r.Text(); !strings.Contains(s, "Needs you now") || !strings.Contains(s, "2.0 GB") {
		t.Fatal(s)
	}
}

func TestWeekly(t *testing.T) {
	build := func(from, to time.Time) (Report, error) { return Build(nil, nil, from, to), nil }
	for at, want := range map[time.Time]string{
		t0.Add(-time.Minute):    "",
		t0:                      "report-2026-12-21",
		t0.Add(10 * time.Hour):  "report-2026-12-21",
		t0.Add(24 * time.Hour):  "",
		t0.Add(168 * time.Hour): "report-2026-12-28",
	} {
		e, due, err := Weekly(at, build)
		if err != nil || due != (want != "") || e.ID != want {
			t.Errorf("%s: %q %v %v, want %q", at, e.ID, due, err, want)
		}
	}
}
