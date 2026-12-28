package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

func TestDrawDay(t *testing.T) {
	from := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	at := func(step int, req, errs int64) db.Flow {
		return db.Flow{At: from.Add(time.Duration(step) * dayStep), Requests: req, Errors: errs}
	}
	ev := func(kind string, after time.Duration) compile.StoredEvent {
		return compile.StoredEvent{Event: release.Event{Kind: kind, Message: "server errors 12%", At: from.Add(after)}}
	}
	// Two stretches with nothing measured between them; one step had errors.
	d := drawDay([]db.Flow{at(-1, 9, 9), at(0, 100, 0), at(1, 400, 0), at(5, 100, 9), at(96, 1, 1)},
		[]compile.StoredEvent{ev(release.KindRolledBack, 12*time.Hour), ev(release.KindPromoted, 25*time.Hour)}, from)
	if strings.Count(d.Path, "M") != 2 || strings.Count(d.Path, "Z") != 2 || !strings.HasPrefix(d.Path, "M0 ") {
		t.Errorf("a gap is a gap: %s", d.Path)
	}
	if d.Bad != "M50 0h10v40h-10Z" || !d.Served || d.Total != "600" || d.Failed != "1.5%" {
		t.Errorf("%+v", d)
	}
	if len(d.Marks) != 1 || d.Marks[0].X != "50" || d.Marks[0].Mode != "stop" || d.Marks[0].Title != "Rolled back. Server errors 12%" {
		t.Errorf("%+v", d.Marks)
	}
	var pts []*[3]int64
	if err := json.Unmarshal([]byte(d.Points), &pts); err != nil || len(pts) != daySteps || pts[2] != nil || pts[1][1] != 400 {
		t.Errorf("%v %v", pts, err)
	}
	// What serves nothing is a thin line; what is unknown is none.
	if d := drawDay([]db.Flow{at(0, 0, 0)}, nil, from); d.Served || d.Path == "" {
		t.Errorf("%+v", d)
	}
	if d := drawDay(nil, nil, from); d.Path != "" {
		t.Errorf("%+v", d)
	}
}

func TestCount(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1234: "1.23k", 999_499: "999k", 999_600: "1M", 41_200_000: "41.2M"} {
		if got := count(n); got != want {
			t.Errorf("%d: %s, want %s", n, got, want)
		}
	}
	if got := share(0.000001); got != "under 0.01%" {
		t.Error(got)
	}
}
