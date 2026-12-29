package web

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// A day is an app's last 24 hours as one ribbon: as thick as it was busy, red
// where visitors got errors, missing where nothing was measured, with a mark
// for each release and problem.
type day struct {
	Path   string // closed SVG path in a box of dayW by dayH
	Bad    string // the parts of it with errors, a box each
	Marks  []dayMark
	Points string // JSON for the script: [when, requests, errors] of each step, null where nothing was measured
	Served bool   // it answers requests; else the ribbon only says that it ran
	Total  string
	Failed string  // share of requests, "" for none
	last   float64 // half its thickness at the end
}

type dayMark struct {
	X           string // percent of the width
	Mode, Title string
}

const (
	dayW, dayH = 960.0, 40.0
	dayStep    = 15 * time.Minute
	daySteps   = 96
	dayFails   = 0.01 // the share of errors in a step that is drawn red
)

// dayFrom is where the day that ends now starts.
func dayFrom(now time.Time) time.Time {
	return now.UTC().Truncate(dayStep).Add(-(daySteps - 1) * dayStep)
}

// hours are the times written under a day.
func hours(now time.Time) []time.Time {
	var out []time.Time
	for i := range 4 {
		out = append(out, dayFrom(now).Add(time.Duration(i)*6*time.Hour))
	}
	return out
}

// days draws the day of everything on the board.
func (h *handler) days(ctx context.Context, b board) error {
	from := dayFrom(time.Now())
	flows, err := h.DB.Flows(ctx, from, dayStep)
	if err != nil {
		return err
	}
	turns, err := h.DB.Turns(ctx, from)
	if err != nil {
		return err
	}
	of := map[string][]compile.StoredEvent{}
	for _, e := range turns {
		of[e.Service] = append(of[e.Service], e)
	}
	for _, p := range b.Projects {
		for _, ls := range [][]line{p.Lines, p.Previews} {
			for i := range ls {
				id := p.Name + "-" + ls[i].Name
				ls[i].Day = drawDay(flows[plan.ServiceSubject(id)], of[id], from)
			}
		}
		for i := range p.Adopted {
			p.Adopted[i].Day = drawDay(flows[plan.ContainerSubject(p.Adopted[i].Name)], of[p.Name+"-"+p.Adopted[i].Name], from)
		}
	}
	return nil
}

func drawDay(fs []db.Flow, evs []compile.StoredEvent, from time.Time) *day {
	d := new(day)
	var steps [daySteps]*db.Flow
	points := make([]*[3]int64, daySteps)
	var most, total, failed int64
	for _, f := range fs {
		i := int(f.At.Sub(from) / dayStep)
		if f.At.Before(from) || i < 0 || i >= len(steps) || i >= len(points) {
			continue
		}
		steps[i], points[i] = &f, &[3]int64{f.At.UnixMilli(), f.Requests, f.Errors}
		most, total, failed = max(most, f.Requests), total+f.Requests, failed+f.Errors
	}
	d.Served, d.Total = total > 0, count(total)
	if failed > 0 {
		d.Failed = share(float64(failed) / float64(total))
	}
	width := dayW / daySteps
	half := func(f *db.Flow) float64 { // the root keeps quiet hours visible beside busy ones
		if most == 0 {
			return 1.5
		}
		return 1.5 + (dayH/2-3.5)*math.Sqrt(float64(f.Requests)/float64(most))
	}
	if f := steps[daySteps-1]; f != nil {
		d.last = half(f)
	} else if f := steps[daySteps-2]; f != nil { // the quarter of an hour that just began
		d.last = half(f)
	}
	var path, bad strings.Builder
	for i := 0; i < daySteps; {
		if steps[i] == nil {
			i++
			continue
		}
		j := i
		for j < daySteps && steps[j] != nil {
			j++
		}
		// One stretch: over the top to the right, back below. Each point pulls
		// the curve, which passes halfway between two.
		type pt struct{ x, y float64 }
		top := []pt{{float64(i) * width, half(steps[i])}}
		for k := i; k < j; k++ {
			top = append(top, pt{(float64(k) + 0.5) * width, half(steps[k])})
		}
		top = append(top, pt{float64(j) * width, half(steps[j-1])})
		curve := func(ps []pt, side float64) {
			for k := 1; k < len(ps)-1; k++ {
				next := pt{(ps[k].x + ps[k+1].x) / 2, (ps[k].y + ps[k+1].y) / 2}
				if k == len(ps)-2 {
					next = ps[k+1]
				}
				fmt.Fprintf(&path, "Q%s %s %s %s", num(ps[k].x), num(dayH/2+side*ps[k].y), num(next.x), num(dayH/2+side*next.y))
			}
		}
		fmt.Fprintf(&path, "M%s %s", num(top[0].x), num(dayH/2-top[0].y))
		curve(top, -1)
		slices.Reverse(top)
		fmt.Fprintf(&path, "L%s %s", num(top[0].x), num(dayH/2+top[0].y))
		curve(top, 1)
		path.WriteString("Z")
		i = j
	}
	for i, f := range steps {
		if f != nil && f.Errors > 1 && float64(f.Errors) >= dayFails*float64(f.Requests) {
			fmt.Fprintf(&bad, "M%s 0h%sv%sh-%sZ", num(float64(i)*width), num(width), num(dayH), num(width))
		}
	}
	d.Path, d.Bad = path.String(), bad.String()
	for _, e := range evs {
		if x := float64(e.At.Sub(from)) / float64(daySteps*dayStep) * 100; x >= 0 && x <= 100 {
			mode := eventMode(e.Kind)
			if mode == "" {
				mode = "off"
			}
			d.Marks = append(d.Marks, dayMark{X: num(x), Mode: mode, Title: kindName(e.Kind) + ". " + sentence(e.Message)})
		}
	}
	b, _ := json.Marshal(points)
	d.Points = string(b)
	return d
}

// count says a number as people read it: 940, 9.4k, 1.2M.
func count(n int64) string {
	v := float64(n)
	switch {
	case v < 1000:
		return strconv.FormatInt(n, 10)
	case v < 999_500:
		return strconv.FormatFloat(roundTo(v/1000, 3), 'f', -1, 64) + "k"
	}
	return strconv.FormatFloat(roundTo(v/1e6, 3), 'f', -1, 64) + "M"
}

// share is a small share in percent, never rounded down to none.
func share(v float64) string {
	if v < 0.0001 {
		return "<0.01%"
	}
	return strconv.FormatFloat(roundTo(v*100, 2), 'f', -1, 64) + "%"
}

// tabOf is the tab asked for, "" for the first.
func tabOf(r *http.Request, tabs ...string) string {
	if t := r.URL.Query().Get("tab"); slices.Contains(tabs, t) {
		return t
	}
	return ""
}
