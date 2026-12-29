package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
)

// chart is one measure over time: one line, one axis, drawn on the server. The
// page's script adds the reading under the pointer.
type chart struct {
	Title   string
	Line    string // SVG path data in a box of chartW by chartH
	Fill    string
	Limit   string // y of a limit worth drawing, "" for none
	LimitAt string // its value in words
	Top     string // value at the upper edge
	Average string
	Highest string
	Bad     bool   // more than none is a fault (server errors)
	Points  string // JSON for the script: [x, when, value] of each step
	Empty   bool
}

const (
	chartW = 600.0
	chartH = 96.0
)

// spans are the ranges a chart can show.
var spans = []struct{ Key, Name string }{{"1h", "Hour"}, {"24h", "Day"}, {"7d", "Week"}, {"30d", "Month"}, {"365d", "Year"}}

type charts struct {
	Last     string
	Spans    []spanLink
	From, To time.Time
	Step     time.Duration
	Charts   []chart
	Rows     []tableRow // the same as a table
	Heads    []string
	Restarts int
	OOM      int
	Of       string // as the API and the CLI name it
}

type spanLink struct {
	Name, URL string
	Now       bool
}

type tableRow struct {
	At    time.Time
	Cells []string
}

// measure is how a chart reads a point; ok is false when the step has no value.
type measure struct {
	title string
	val   func(api.MetricValue) (v float64, ok bool)
	top   func(api.MetricValue) float64 // the highest inside the step, nil for val
	unit  func(float64) string
	busy  bool // the average counts each step by its requests
	limit float64
	whole bool    // the limit is all there is, so it is always in view
	least float64 // the axis is never shorter, so noise does not look like load
	bad   bool
	bytes bool // the axis ends at a round number of kB, MB or GB
}

func bytesOf(b float64) string {
	for _, u := range []string{"B", "kB", "MB"} {
		if b < 1000 {
			return strconv.FormatFloat(roundTo(b, 3), 'f', -1, 64) + " " + u
		}
		b /= 1024
	}
	return strconv.FormatFloat(roundTo(b, 3), 'f', -1, 64) + " GB"
}

// roundTo keeps digits significant digits, and whole numbers whole.
func roundTo(v float64, digits int) float64 {
	if v == 0 {
		return 0
	}
	p := math.Pow(10, math.Max(0, float64(digits-1)-math.Floor(math.Log10(math.Abs(v)))))
	return math.Round(v*p) / p
}

func plain(unit string) func(float64) string {
	return func(v float64) string { return strconv.FormatFloat(roundTo(v, 3), 'f', -1, 64) + unit }
}

// coresOf keeps hundredths of a core: less is noise.
func coresOf(v float64) string {
	if v > 0 && v < 0.01 {
		return "under 0.01"
	}
	return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64)
}

func has(f func(api.MetricValue) float64) func(api.MetricValue) (float64, bool) {
	return func(p api.MetricValue) (float64, bool) { return f(p), true }
}

// draw makes the chart of m over the points.
func draw(m measure, ps []api.MetricValue, from, to time.Time, step time.Duration) chart {
	c := chart{Title: m.title, Bad: m.bad}
	type dot struct {
		at time.Time
		v  float64
	}
	var dots []dot
	sum, weight, high := 0.0, 0.0, 0.0
	for _, p := range ps {
		v, ok := m.val(p)
		if !ok || p.At.Before(from) {
			continue
		}
		dots = append(dots, dot{p.At, v})
		t := v
		if m.top != nil {
			t = max(v, m.top(p))
		}
		w := 1.0
		if m.busy {
			w = float64(p.Requests)
		}
		sum, weight, high = sum+v*w, weight+w, max(high, t)
	}
	if len(dots) == 0 {
		c.Empty = true
		return c
	}
	shown := slices.MaxFunc(dots, func(a, b dot) int { return compare(a.v, b.v) }).v
	top := nice(max(shown, m.least))
	if m.bytes {
		top = niceBytes(max(shown, m.least))
	}
	if m.limit > 0 {
		c.LimitAt = m.unit(m.limit)
		if m.whole || shown > m.limit*0.4 { // near enough to matter
			top = max(top, m.limit*1.05)
			c.Limit = num(chartH - m.limit/top*chartH)
		}
	}
	c.Top, c.Average, c.Highest = m.unit(top), m.unit(sum/max(weight, 1)), m.unit(high)
	x := func(t time.Time) float64 { return float64(t.Sub(from)) / float64(to.Sub(from)) * chartW }
	var line, fill strings.Builder
	points := make([][3]any, 0, len(dots))
	for i := 0; i < len(dots); {
		j := i + 1 // a stretch without a missing step
		for j < len(dots) && dots[j].at.Sub(dots[j-1].at) <= step*3/2 {
			j++
		}
		x0, x1 := x(dots[i].at), 0.0
		for k := i; k < j; k++ {
			cmd := "L"
			if k == i {
				cmd = "M"
			}
			x1 = x(dots[k].at)
			fmt.Fprintf(&line, "%s%s %s", cmd, num(x1), num(chartH-dots[k].v/top*chartH))
			points = append(points, [3]any{roundTo(x1/chartW, 4), dots[k].at.UnixMilli(), m.unit(dots[k].v)})
		}
		if j == i+1 { // a lone step is drawn as wide as it is
			x1 = min(x(dots[i].at.Add(step)), chartW)
			fmt.Fprintf(&line, "L%s %s", num(x1), num(chartH-dots[i].v/top*chartH))
		}
		seg := line.String()[strings.LastIndex(line.String(), "M"):]
		fmt.Fprintf(&fill, "%sL%s %sL%s %sZ", seg, num(x1), num(chartH), num(x0), num(chartH))
		i = j
	}
	c.Line, c.Fill = line.String(), fill.String()
	b, _ := json.Marshal(points)
	c.Points = string(b)
	return c
}

func compare(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func num(v float64) string { return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64) }

// nice is the round number at or above v an axis ends at.
func nice(v float64) float64 {
	if v <= 0 {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 1.5, 2, 3, 5, 7.5, 10} {
		if m*p >= v {
			return m * p
		}
	}
	return 10 * p
}

// niceBytes is the same in steps of 1024.
func niceBytes(v float64) float64 {
	u := 1.0
	for v/u >= 1000 {
		u *= 1024
	}
	if n := nice(v / u); n < 1000 {
		return n * u
	}
	return 1024 * u
}

// history reads and draws what subject used and served in the asked range.
func (h *handler) history(r *http.Request, subject, of string) (charts, error) {
	d := charts{Last: r.URL.Query().Get("last"), Of: of}
	if !slices.ContainsFunc(spans, func(s struct{ Key, Name string }) bool { return s.Key == d.Last }) {
		d.Last = "24h"
	}
	for _, s := range spans {
		q := url.Values{"last": {s.Key}}
		if tab := r.URL.Query().Get("tab"); tab != "" {
			q.Set("tab", tab)
		}
		d.Spans = append(d.Spans, spanLink{Name: s.Name, URL: "?" + q.Encode(), Now: s.Key == d.Last})
	}
	span, err := api.ParseSpan(d.Last)
	if err != nil {
		return d, err
	}
	d.Step = api.MetricStep(span)
	now := time.Now().UTC()
	d.To, d.From = now, now.Add(-span).Truncate(d.Step)
	raw, err := h.DB.Metrics(r.Context(), subject, d.From, now, d.Step)
	if err != nil {
		return d, err
	}
	ps := make([]api.MetricValue, len(raw))
	limit := 0.0
	for i, p := range raw {
		ps[i] = api.ValueOf(p)
		limit = float64(p.MemLimit)
		d.Restarts += p.Restarts
		d.OOM += p.OOM
	}
	// The last step is not over yet: its sums are for the part that is.
	secs := func(p api.MetricValue) float64 { return max(min(now.Sub(p.At), d.Step), time.Minute).Seconds() }
	served := slices.ContainsFunc(ps, func(p api.MetricValue) bool { return p.Requests > 0 })
	var ms []measure
	if served {
		ms = append(ms,
			measure{title: "Requests a minute", val: has(func(p api.MetricValue) float64 { return float64(p.Requests) * 60 / secs(p) }), unit: plain(""), least: 1},
			measure{title: "Server errors", bad: true, busy: true, least: 0.01, val: func(p api.MetricValue) (float64, bool) {
				return float64(p.Errors) / float64(max(p.Requests, 1)), p.Requests > 0
			}, unit: func(v float64) string { return plain("%")(v * 100) }},
			measure{title: "95% answered within", busy: true, val: func(p api.MetricValue) (float64, bool) { return p.P95, p.Requests > 0 }, unit: plain(" ms"), least: 10})
	}
	cores := func(v float64) string { return coresOf(v) + " cores" }
	ms = append(ms,
		measure{title: "CPU", val: has(func(p api.MetricValue) float64 { return p.CPU }), top: func(p api.MetricValue) float64 { return p.CPUMax }, unit: cores, least: 0.1},
		measure{title: "Memory", val: has(func(p api.MetricValue) float64 { return float64(p.Mem) }), top: func(p api.MetricValue) float64 { return float64(p.MemMax) }, unit: bytesOf, bytes: true, limit: limit, whole: subject == plan.SubjectHost})
	if subject == plan.SubjectHost {
		total := 0.0
		if len(ps) > 0 {
			total = float64(ps[len(ps)-1].DiskTotal)
		}
		ms = append(ms,
			measure{title: "Fullest disk", val: func(p api.MetricValue) (float64, bool) { return float64(p.DiskUsed), p.DiskTotal > 0 }, unit: bytesOf, bytes: true, limit: total, whole: true},
			measure{title: "Waiting for a CPU", val: has(func(p api.MetricValue) float64 { return p.Pressure }), unit: plain("%"), least: 10})
	}
	rate := func(v float64) string { return bytesOf(v) + "/s" }
	ms = append(ms,
		measure{title: "Network in", val: has(func(p api.MetricValue) float64 { return float64(p.NetRx) / secs(p) }), unit: rate, bytes: true, least: 1000},
		measure{title: "Network out", val: has(func(p api.MetricValue) float64 { return float64(p.NetTx) / secs(p) }), unit: rate, bytes: true, least: 1000},
		measure{title: "Disk reads", val: has(func(p api.MetricValue) float64 { return float64(p.DiskRead) / secs(p) }), unit: rate, bytes: true, least: 1000},
		measure{title: "Disk writes", val: has(func(p api.MetricValue) float64 { return float64(p.DiskWrite) / secs(p) }), unit: rate, bytes: true, least: 1000})
	for _, m := range ms {
		d.Heads = append(d.Heads, m.title)
		d.Charts = append(d.Charts, draw(m, ps, d.From, d.To, d.Step))
	}
	for _, p := range slices.Backward(ps) {
		row := tableRow{At: p.At}
		for _, m := range ms {
			cell := "–"
			if v, ok := m.val(p); ok {
				cell = m.unit(v)
			}
			row.Cells = append(row.Cells, cell)
		}
		d.Rows = append(d.Rows, row)
	}
	return d, nil
}

// ---- the machine and what runs on it ----

type machineRow struct {
	Name   string
	URL    string // "" for what has no page
	Mode   string
	Status string
	Copies int
	Use    *api.MetricValue // nil when nothing was measured lately
}

type machineData struct {
	Tab     string
	History charts
	Now     *api.MetricValue
	Apps    []machineRow
	Others  []machineRow
	Silent  string // why the list may be out of date
	Reboot  *rebootView
	Disk    *plan.DiskStatus
	Monitor *monitorView
	Update  *plan.UpdateStatus
}

type monitorView struct {
	On       bool   `json:"on"`
	URL      string `json:"url"`
	State    string `json:"state"`
	Why      string `json:"why"`
	KeepDays int    `json:"keep_days"`
	NeedsMB  int    `json:"needs_mb"`
}

// monitoring is nil when it cannot be turned on here.
func (h *handler) monitoring(r *http.Request) *monitorView {
	v := new(monitorView)
	if code, b := h.call(r, http.MethodGet, "/v1/monitoring", nil); code != http.StatusOK || json.Unmarshal(b, v) != nil {
		return nil
	}
	return v
}

func (h *handler) grafanaPassword(w http.ResponseWriter, r *http.Request) {
	code, b := h.call(r, http.MethodGet, "/v1/monitoring/password", nil)
	var out struct{ Password string }
	if code != http.StatusOK || json.Unmarshal(b, &out) != nil {
		h.refuse(w, code, apiError(b))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.pages["machine"].ExecuteTemplate(w, "grafana-password", out); err != nil {
		h.Log.Error("render", "page", "grafana-password", "err", err)
	}
}

type rebootView struct {
	plan.RebootStatus
	Quiet *time.Time `json:"quiet"`
}

// upkeep asks for all at once; what the agent does not answer is left out.
func (h *handler) upkeep(r *http.Request) (reboot *rebootView, disk *plan.DiskStatus, update *plan.UpdateStatus) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	get := func(path string, out any) bool {
		code, body := h.call(r.WithContext(ctx), http.MethodGet, path, nil)
		return code == http.StatusOK && json.Unmarshal(body, out) == nil
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if v := new(rebootView); get("/v1/server/reboot", v) {
			reboot = v
		}
	})
	wg.Go(func() {
		if v := new(plan.DiskStatus); get("/v1/server/disk", v) {
			disk = v
		}
	})
	wg.Go(func() {
		if v := new(plan.UpdateStatus); get("/v1/update", v) {
			update = v
		}
	})
	wg.Wait()
	return reboot, disk, update
}

// planReboot takes the time as the browser sends it, or none for now.
func (h *handler) planReboot(w http.ResponseWriter, r *http.Request) {
	at := time.Now()
	said := "The server restarts within a minute. This page comes back by itself"
	if v := field(r, "at"); v != "" {
		var err error
		if at, err = time.Parse(time.RFC3339, v); err != nil {
			h.refuse(w, http.StatusUnprocessableEntity, "choose a day and a time")
			return
		}
		if at.Before(time.Now()) {
			h.refuse(w, http.StatusUnprocessableEntity, "that is in the past")
			return
		}
		said = "Restart planned"
	}
	h.act(w, r, http.MethodPost, "/v1/server/reboot", map[string]any{"at": at.UTC()}, said, "")
}

func (h *handler) machine(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d := machineData{Tab: tabOf(r, "upkeep")}
	var err error
	if d.Tab == "" {
		if d.History, err = h.history(r, plan.SubjectHost, "host"); err != nil {
			h.oops(w, "read the measurements", err)
			return
		}
	}
	latest, err := h.DB.LatestMetrics(ctx, time.Now(), api.AgentLateAfter+time.Minute)
	if err != nil {
		h.oops(w, "read the measurements", err)
		return
	}
	use := map[string]*api.MetricValue{}
	for _, p := range latest {
		v := api.ValueOf(p)
		use[p.Subject] = &v
	}
	d.Now = use[plan.SubjectHost]
	snap, err := h.DB.Snapshot(ctx)
	if err != nil {
		h.oops(w, "read the projects", err)
		return
	}
	var upkeep sync.WaitGroup
	if d.Tab == "upkeep" {
		upkeep.Go(func() { d.Reboot, d.Disk, d.Update = h.upkeep(r) })
		upkeep.Go(func() { d.Monitor = h.monitoring(r) })
	}
	cs, err := h.containers(r)
	upkeep.Wait()
	if err != nil {
		d.Silent = err.Error()
	}
	bySubject := map[string][]plan.ContainerInfo{}
	for _, c := range cs {
		if c.Subject != "" {
			bySubject[c.Subject] = append(bySubject[c.Subject], c)
		}
	}
	add := func(list *[]machineRow, name, link, subject string) {
		row := machineRow{Name: name, URL: link, Use: use[subject], Mode: "off"}
		for _, c := range bySubject[subject] {
			if c.State == "running" {
				row.Copies++
			}
		}
		switch infos := bySubject[subject]; {
		case len(infos) == 0 && d.Silent != "":
			row.Status, row.Mode = "Not known now", "wait"
		case len(infos) == 0:
			row.Status = "Not running"
		case row.Copies > 1:
			row.Status, row.Mode = plural(row.Copies, "copy"), "go"
			row.Status = strings.Replace(row.Status, "copys", "copies", 1)
		default:
			i := max(slices.IndexFunc(infos, func(c plan.ContainerInfo) bool { return c.State == "running" }), 0)
			row.Status, row.Mode = infos[i].Status, containerMode(infos[i])
		}
		*list = append(*list, row)
		delete(bySubject, subject)
		delete(use, subject)
	}
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			add(&d.Apps, p.Name+"/"+s.Name, "/app/projects/"+p.Name+"/"+s.Name, plan.ServiceSubject(p.Name+"-"+s.Name))
		}
	}
	rest := map[string]bool{}
	for s := range bySubject {
		rest[s] = true
	}
	for s := range use {
		rest[s] = rest[s] || d.Silent != "" // measured, and nobody to ask whether it still runs
	}
	for s, ok := range rest {
		if name, isC := strings.CutPrefix(s, plan.ContainerSubject("")); isC && ok {
			add(&d.Others, name, "/app/containers/"+url.PathEscape(name), s)
		}
	}
	slices.SortFunc(d.Others, func(a, b machineRow) int { return strings.Compare(a.Name, b.Name) })
	h.show(w, "machine", "Server", "machine", d)
}

func containerMode(c plan.ContainerInfo) string {
	switch {
	case c.State == "running" && strings.Contains(c.Status, "unhealthy"), c.State == "restarting", c.State == "dead":
		return "stop"
	case c.State == "running" && strings.Contains(c.Status, "health: starting"), c.State == "paused":
		return "wait"
	case c.State == "running":
		return "go"
	}
	return "off"
}

// containers asks the agent, briefly: a page must not hang on one that is away.
func (h *handler) containers(r *http.Request) ([]plan.ContainerInfo, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	code, body := h.call(r.WithContext(ctx), http.MethodGet, "/v1/containers", nil)
	if code != http.StatusOK {
		return nil, errors.New(apiError(body))
	}
	var cs []plan.ContainerInfo
	return cs, json.Unmarshal(body, &cs)
}

type containerData struct {
	Foreign bool // not one of Zyphron's: the owner may stop and start it
	Info    plan.ContainerInfo
	Mode    string
	History charts
	Silent  string
}

func (h *handler) container(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	d := containerData{Info: plan.ContainerInfo{Name: name}, Mode: "off"}
	cs, err := h.containers(r)
	if err != nil {
		d.Silent = err.Error()
	}
	i := slices.IndexFunc(cs, func(c plan.ContainerInfo) bool { return c.Name == name })
	if i >= 0 {
		d.Info, d.Mode = cs[i], containerMode(cs[i])
		adopted, err := h.DB.ListAdopted(r.Context(), "")
		if err != nil {
			h.oops(w, "read the adopted containers", err)
			return
		}
		d.Foreign = !cs[i].Managed && !slices.ContainsFunc(adopted, func(a plan.Adopted) bool { return a.Name == name })
	}
	if d.History, err = h.history(r, plan.ContainerSubject(name), "container:"+name); err != nil {
		h.oops(w, "read the measurements", err)
		return
	}
	if i < 0 && len(d.History.Rows) == 0 && d.Silent == "" {
		h.notFound(w, r, "There is no container called "+name+" on this server.")
		return
	}
	h.show(w, "container", name, "machine", d)
}

// ---- logs ----

var logSpans = []struct{ Key, Name string }{{"15m", "15 minutes"}, {"1h", "Hour"}, {"24h", "Day"}, {"7d", "Week"}, {"30d", "Month"}}

func (h *handler) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	of, last := q.Get("of"), q.Get("last")
	if _, err := api.ParseSpan(last); err != nil {
		last = "1h"
	}
	back := "/app/projects/" + of
	if name, ok := strings.CutPrefix(of, "container:"); ok {
		back = "/app/containers/" + url.PathEscape(name)
	}
	if s, err := api.MetricSubject(of); err != nil || s == plan.SubjectHost {
		h.notFound(w, r, "There are no logs here.")
		return
	}
	project, service, nav := "", "", "machine"
	if !strings.HasPrefix(of, "container:") {
		project, service, _ = strings.Cut(of, "/")
		nav = "overview"
	}
	h.show(w, "logs", "Logs of "+strings.TrimPrefix(of, "container:"), nav, map[string]any{"Project": project, "Service": service, "Of": of, "Name": strings.TrimPrefix(of, "container:"), "Back": back,
		"Last": last, "Search": q.Get("search"), "Spans": logSpans,
		"Stream": "/app/logs/stream?" + url.Values{"of": {of}, "last": {last}, "search": {q.Get("search")}}.Encode()})
}

// logStream sends what is there and then what comes, asking the agent every two
// seconds for lines after the last one.
func (h *handler) logStream(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := h.streamContext(r)
	defer cancel()
	r = r.WithContext(ctx)
	q := url.Values{"limit": {"1000"}}
	for _, k := range []string{"of", "last", "search"} {
		q.Set(k, r.URL.Query().Get(k))
	}
	if at := cmp.Or(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("after")); at != "" {
		q.Set("after", at)
	}
	send, ok := sse(w)
	if !ok {
		return
	}
	failing := false
	for first := true; ; first = false {
		code, body := h.call(r, http.MethodGet, "/v1/logs?"+q.Encode(), nil)
		if ctx.Err() != nil {
			return
		}
		var a plan.LogAnswer
		switch {
		case code != http.StatusOK:
			if !failing {
				b, _ := json.Marshal(apiError(body))
				send("", "trouble", string(b))
			}
			failing = true
		case json.Unmarshal(body, &a) == nil:
			if len(a.Lines) > 0 || first || failing {
				last := q.Get("after")
				if n := len(a.Lines); n > 0 {
					last = a.Lines[n-1].At.Format(time.RFC3339Nano)
					q.Set("after", last)
				}
				b, _ := json.Marshal(a)
				send(last, "lines", string(b))
			}
			failing = false
		}
		wait := 2 * time.Second
		if failing {
			wait = 10 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			if len(a.Lines) == 0 {
				send("", "beat", "")
			}
		}
	}
}
