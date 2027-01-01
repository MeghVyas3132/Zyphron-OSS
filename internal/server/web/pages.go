package web

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/explain"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/domains"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
)

// page is what every template gets.
type page struct {
	Title string
	Nav   string // the current section of the top bar
	Lite  bool
	Ask   bool // a language model is connected
	Data  any
}

func (h *handler) show(w http.ResponseWriter, name, title, nav string, data any) {
	p := page{Title: title, Nav: nav, Lite: h.Lite, Data: data}
	if h.Explain != nil {
		c, err := h.Explain.Get(context.Background()) // from memory, but for the first time
		p.Ask = err == nil && c != nil
	}
	h.render(w, http.StatusOK, name, p)
}

func (h *handler) parse() error {
	funcs := template.FuncMap{
		"asset": func(name string) (string, error) {
			sum, ok := h.assets[name]
			if !ok {
				return "", fmt.Errorf("no asset %q: run npm run build in web/", name)
			}
			return "/static/" + name + "?v=" + sum, nil
		},
		"icon":      icon,
		"ago":       ago,
		"hour":      func(t time.Time) string { return t.UTC().Format("15:04") },
		"stamp":     func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
		"clock":     func(t time.Time) string { return t.UTC().Format("Jan 2, 15:04:05 UTC") },
		"day":       func(t time.Time) string { return t.UTC().Format("2 Jan 2006, 15:04 UTC") },
		"took":      took,
		"image":     shortImage,
		"sha":       func(s string) string { return s[:min(len(s), 7)] },
		"pct":       func(f float64) string { return strconv.FormatFloat(math.Round(f*1000)/10, 'f', -1, 64) + "%" },
		"gb":        func(b uint64) string { return fmt.Sprintf("%.1f", float64(b)/(1<<30)) },
		"used":      func(total, free uint64) uint64 { return total - min(free, total) },
		"num":       func(m map[string]float64, k string) float64 { return m[k] },
		"has":       func(m map[string]float64, k string) bool { _, ok := m[k]; return ok },
		"mode":      eventMode,
		"join":      strings.Join,
		"command":   plan.JoinCommand,
		"headers":   headerLines,
		"span":      ops.Span,
		"momentary": ops.Momentary,
		"kindof":    kindName,
		"sentence":  sentence,
		"status":    statusName,
		"b64":       func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) },
		"version":   func() string { return version.Version },
		"bytes":     func(b int64) string { return bytesOf(float64(b)) },
		"cores":     coresOf,
		"tokenof": func(kind string) string {
			return map[string]string{db.KindOwner: "An owner token without a name", db.KindAgent: "The agent", db.KindWatch: "The outside monitor"}[kind]
		},
		"add":   func(a, b int) int { return a + b },
		"minus": func(a int) int { return -a },
	}
	h.pages = map[string]*template.Template{}
	for name, layout := range map[string]string{"landing": "public", "login": "public", "passkey": "public", "status": "public",
		"notfound": "app", "overview": "app", "project": "app", "service": "app", "runs": "app", "run": "app",
		"activity": "app", "incidents": "app", "settings": "app", "machine": "app", "container": "app", "logs": "app", "backups": "app", "existing": "app", "existing-app": "app", "ask": "app"} {
		t, err := template.New(name).Funcs(funcs).ParseFS(templateFiles, "templates/"+layout+".html", "templates/parts.html", "templates/"+name+".html")
		if err != nil {
			return err
		}
		h.pages[name] = t
	}
	return nil
}

// ---- wording ----

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 24*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	case d < 30*24*time.Hour:
		return plural(int(d.Hours()/24), "day") + " ago"
	}
	return t.UTC().Format("2 Jan 2006")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return strconv.Itoa(n) + " " + unit + "s"
}

func took(from time.Time, to *time.Time) string {
	end := time.Now()
	if to != nil {
		end = *to
	}
	d := end.Sub(from).Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
}

// shortImage is an image reference as people read it: the registry and most of
// a digest left out.
func shortImage(ref string) string {
	name, digest, pinned := strings.Cut(ref, "@sha256:")
	if i := strings.Index(name, "/"); i > 0 && strings.ContainsAny(name[:i], ".:") {
		name = name[i+1:]
	}
	if pinned {
		return name + "@" + digest[:min(len(digest), 10)]
	}
	return name
}

var kindNames = map[string]string{
	release.KindStarted: "Release started", release.KindStep: "Traffic moved", release.KindPromoted: "Promoted",
	release.KindRolledBack: "Rolled back", release.KindFailed: "Release failed", release.KindPaused: "Paused",
	release.KindResumed: "Resumed", release.KindLowTraffic: "Low traffic",
	release.KindStableUnhealthy: "Live version unhealthy", release.KindStableRecovered: "Live version recovered",
	"incident.oom": "Out of memory", "incident.site_down": "Site down", "incident.agent_silent": "Agent silent",
	"incident.watch_silent": "Outside monitor silent", "incident.adopted_missing": "Adopted container missing",
	"incident.adopted_drift": "Adopted container changed", "incident.adopted_down": "Adopted container down",
	"incident.adopted_settings": "Settings not applied", "resource.raised": "Memory limit raised",
	"host.memory_low": "Host memory low", "host.disk_low": "Disk low", "host.cpu_pressure": "CPU pressure",
	"cert.expiring": "Certificate expiring", "cert.expired": "Certificate expired",
	"cron.failed": "Cron job failed", "cron.skipped": "Cron job skipped",
	"backup.failed": "Backup failed", "backup.test_failed": "Backup test failed",
	domains.KindVerified: "Domain verified", domains.KindFailing: "Domain failing", domains.KindUnrouted: "Domain unrouted",
	"preview.closed": "Preview removed", "preview.evicted": "Preview replaced",
	"incident.service_down": "Not answering", "incident.copy_down": "A copy is broken", "incident.errors_high": "Too many server errors",
	"incident.docker_down": "Docker unreachable", "incident.edge_down": "No app reachable", "incident.server_off": "Server was off", "incident.component_down": "Part of Zyphron down",
	"care.restarted": "Copy restarted", "care.gave_up": "Restarts did not help", "care.cleaned": "Old images removed",
	"host.docker_crashed": "Docker crashed", "host.disk_filling": "Disk filling up", "host.inodes_low": "Room for files low", "host.reboot_needed": "Restart needed",
	"host.unit_failed": "System unit failed", "host.clock_unsynced": "Clock not synchronised", "host.security_updates": "Security updates waiting",
	"service.deleted": "Service deleted", ops.KindReport: "Weekly report",
	ops.KindScaleUp: "More copies", ops.KindScaleDown: "Fewer copies", ops.KindOverloaded: "Out of CPU",
	ops.KindLeak: "Memory keeps growing", ops.KindTrafficLow: "Visitors stay away",
	"monitoring.on": "Monitoring on", "monitoring.paused": "Monitoring paused",
	"drill.started": "Drill started", "drill.done": "Drill ended",
	"reboot.done": "Server restarted", "reboot.failed": "Restart failed",
	"update.available": "New version of Zyphron", "update.done": "Zyphron updated", "update.failed": "Zyphron not updated",
	"restore.done": "Copy restored", "restore.failed": "Restore failed",
	ops.KindBurn: "Error budget going fast", ops.KindHeld: "Release waits", ops.KindOverridden: "Released without budget",
	"notify.email_failed": "Email not sent", "github.report_failed": "GitHub not updated",
}

func kindName(kind string) string {
	base, resolved := strings.CutSuffix(kind, ".resolved")
	n, ok := kindNames[base]
	if !ok {
		n = strings.NewReplacer(".", " ", "_", " ").Replace(base)
	}
	if resolved {
		n = "Resolved: " + strings.ToLower(n[:1]) + n[1:]
	}
	return n
}

// eventMode is the lamp beside an event: go, stop, wait or "" for none.
func eventMode(kind string) string {
	switch {
	case strings.HasSuffix(kind, ".resolved"), kind == release.KindPromoted, kind == release.KindStableRecovered, kind == "reboot.done", kind == "update.done", kind == domains.KindVerified:
		return "go"
	case kind == release.KindRolledBack, kind == release.KindFailed, kind == "cert.expired", kind == domains.KindUnrouted,
		strings.HasSuffix(kind, "failed"), kind == "care.gave_up", strings.HasPrefix(kind, "incident."):
		return "stop"
	case strings.HasPrefix(kind, "host."), strings.HasPrefix(kind, "cert."), kind == domains.KindFailing, kind == release.KindPaused,
		kind == "cron.skipped", kind == ops.KindHeld, kind == ops.KindOverridden, kind == "care.restarted", kind == release.KindLowTraffic:
		return "wait"
	}
	return ""
}

// headerLines writes header rules as the form takes them, one per line.
func headerLines(m map[string]string) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if m[k] == "" {
			out = append(out, "-"+k)
		} else {
			out = append(out, k+": "+m[k])
		}
	}
	return strings.Join(out, "\n")
}

// sentence starts a message with a capital, unless it starts with an address
// or a name.
func sentence(s string) string {
	word, _, _ := strings.Cut(s, " ")
	if word == "" || word[0] < 'a' || word[0] > 'z' || strings.ContainsAny(word, ":/.-_0123456789") {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

var statusNames = map[string]string{"rolled_back": "Rolled back", "releasing": "Releasing", "promoted": "Promoted"}

func statusName(s string) string {
	if n, ok := statusNames[s]; ok {
		return n
	}
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ---- what the pages show ----

// line is a service as the overview and its own page draw it: traffic from
// its address to the version that serves, and to the one being released.
type line struct {
	Project   string
	Name      string
	Hosts     []string
	Worker    bool // no port: nothing is routed to it
	Stack     string
	Replicas  int // running now
	Stable    *compile.Release
	Candidate *compile.Release
	Strategy  string // of the release in progress
	Weight    int    // percent of traffic the candidate gets
	Paused    bool
	Numbers   map[string]float64 // the release's latest measurements
	Problem   string             // what is wrong with it now ("" for nothing)
	Preview   int                // pull request number
	Day       *day               // what it served in the last 24 hours
}

// Key names the line's own parts in the page.
func (l line) Key() string        { return l.Project + "-" + l.Name }
func (a adoptedLine) Key() string { return "c-" + a.Name }

// Mode is the line's lamp.
func (l line) Mode() string {
	switch {
	case l.Problem != "":
		return "stop"
	case l.Candidate != nil:
		return "wait"
	case l.Stable != nil:
		return "go"
	}
	return "off"
}

// NowLive and NowNew carry the ribbon on from the end of the day: to the live
// version, and to the one being released by its share.
func (l line) NowLive() string { a, _ := l.fork(); return a }
func (l line) NowNew() string  { _, b := l.fork(); return b }

func (l line) fork() (live, next string) {
	from := 1.5
	if l.Day != nil && l.Day.last > from {
		from = l.Day.last
	}
	if l.Candidate == nil {
		return bend(0, from, dayH/2, from), ""
	}
	const gap, least = 5, 1.5
	most := min(from, 13)
	a, b := max(least, most*float64(100-l.Weight)/100), max(least, most*float64(l.Weight)/100)
	top := (dayH - 2*a - 2*b - gap) / 2
	return bend(0, from, top+a, a), bend(from-b, b, top+2*a+gap+b, b)
}

// bend is a band that starts off the ribbon's middle by off, h to either
// side, and ends around y, to to either side.
func bend(off, h, y, to float64) string {
	c := dayH/2 + off
	return fmt.Sprintf("M0 %sC45 %s 45 %s 90 %sH120V%sH90C45 %s 45 %s 0 %sZ", num(c-h), num(c-h), num(y-to), num(y-to), num(y+to), num(y+to), num(c+h), num(c+h))
}

// State says the same in words.
func (l line) State() string {
	switch {
	case l.Problem != "":
		return l.Problem
	case l.Candidate != nil && l.Paused:
		return fmt.Sprintf("Paused at %d%%", l.Weight)
	case l.Candidate != nil && l.Weight > 0:
		return fmt.Sprintf("Releasing, %d%% on the new version", l.Weight)
	case l.Candidate != nil:
		return "Getting the new version ready"
	case l.Stable != nil && l.Worker:
		return "Running"
	case l.Stable != nil:
		return "Live"
	}
	return "Not deployed yet"
}

type board struct {
	Projects  []boardProject
	Problems  []compile.StoredEvent
	WatchSeen time.Time // the monitor on another machine
	Probes    []probe
	Down      []probe
}

type boardProject struct {
	Name     string
	Lines    []line
	Previews []line
	Adopted  []adoptedLine
}

type adoptedLine struct {
	plan.Adopted
	Hosts   []string
	Problem string
	Day     *day
}

// Mode is the container's lamp.
func (a adoptedLine) Mode() string {
	if a.Problem != "" {
		return "stop"
	}
	return "go"
}

// board reads every project (or only one) as it stands.
func (h *handler) board(ctx context.Context, only string) (board, compile.Snapshot, error) {
	var b board
	snap, err := h.DB.Snapshot(ctx)
	if err != nil {
		return b, snap, err
	}
	hosts := map[string][]string{} // by plan service or container name
	p, err := h.DB.LatestPlan(ctx)
	if err != nil && !errors.Is(err, db.ErrNoPlan) {
		return b, snap, err
	}
	for _, r := range p.Routes {
		for _, u := range r.Upstreams {
			hosts[u.Service] = append(hosts[u.Service], r.Hosts...)
		}
	}
	if b.Problems, err = h.DB.OpenProblems(ctx); err != nil {
		return b, snap, err
	}
	problems := map[string]string{}
	for _, e := range b.Problems {
		if e.Service != "" && strings.HasPrefix(e.Kind, "incident.") {
			problems[e.Service] = kindName(e.Kind)
		}
	}
	for _, proj := range snap.Projects {
		if only != "" && proj.Name != only {
			continue
		}
		bp := boardProject{Name: proj.Name}
		for _, s := range proj.Services {
			id := proj.Name + "-" + s.Name
			l := line{Project: proj.Name, Name: s.Name, Hosts: hosts[id], Worker: s.Port == 0, Stack: s.Stack, Replicas: s.Copies(),
				Stable: s.Stable, Candidate: s.Candidate, Problem: problems[id], Preview: s.PreviewPR}
			if s.Candidate != nil {
				if err := h.progress(ctx, &l, s); err != nil {
					return b, snap, err
				}
			}
			if s.PreviewPR != 0 {
				bp.Previews = append(bp.Previews, l)
			} else {
				bp.Lines = append(bp.Lines, l)
			}
		}
		for _, a := range proj.Adopted {
			bp.Adopted = append(bp.Adopted, adoptedLine{Adopted: a, Hosts: hosts[a.Name], Problem: problems[proj.Name+"-"+a.Name]})
		}
		b.Projects = append(b.Projects, bp)
	}
	return b, snap, h.outside(ctx, &b)
}

// outside adds what the monitor on another machine last saw.
func (h *handler) outside(ctx context.Context, b *board) error {
	body, seen, err := h.DB.WatchHeartbeat(ctx)
	if err != nil || body == nil {
		return err
	}
	var hb struct {
		Probes []probe `json:"probes"`
	}
	if err := json.Unmarshal(body, &hb); err != nil {
		h.Log.Error("watch heartbeat", "err", err)
	}
	b.WatchSeen, b.Probes = seen, hb.Probes
	for _, p := range hb.Probes {
		if !p.OK {
			b.Down = append(b.Down, p)
		}
	}
	b.markDown(b.Down)
	return nil
}

// progress fills in how far the release in progress is, from its events.
func (h *handler) progress(ctx context.Context, l *line, s compile.Service) error {
	l.Strategy = strategyOf(s)
	evs, err := h.DB.RecentEvents(ctx, db.EventFilter{Service: l.Project + "-" + l.Name, Release: s.Candidate.ID, Limit: 100})
	if err != nil {
		return err
	}
	weight, pausing := false, false
	for _, e := range evs { // newest first
		if w, ok := e.Numbers["weight"]; ok && !weight {
			l.Weight, weight = int(w), true
		}
		if _, ok := e.Numbers["candidate_requests"]; ok && l.Numbers == nil {
			l.Numbers = e.Numbers
		}
		if !pausing && (e.Kind == release.KindPaused || e.Kind == release.KindResumed) {
			l.Paused, pausing = e.Kind == release.KindPaused, true
		}
	}
	return nil
}

func strategyOf(s compile.Service) string {
	if s.Candidate != nil && s.Candidate.Strategy != "" {
		return s.Candidate.Strategy
	}
	return plan.Service{Strategy: s.Strategy, Replicas: s.Replicas}.EffectiveStrategy()
}

// markDown shows a service whose site does not answer from outside as such.
func (b board) markDown(down []probe) {
	for _, p := range down {
		u, err := url.Parse(p.URL)
		if err != nil {
			continue
		}
		for _, proj := range b.Projects {
			for i := range proj.Lines {
				if l := &proj.Lines[i]; l.Problem == "" && slices.Contains(l.Hosts, u.Hostname()) {
					l.Problem = "Down from outside"
				}
			}
			for i := range proj.Adopted {
				if a := &proj.Adopted[i]; a.Problem == "" && slices.Contains(a.Hosts, u.Hostname()) {
					a.Problem = "Down from outside"
				}
			}
		}
	}
}

type probe struct {
	URL    string `json:"url"`
	OK     bool   `json:"ok"`
	Status int    `json:"status"`
	MS     int64  `json:"ms"`
	Error  string `json:"error"`
}

type overviewData struct {
	board
	Host        *plan.HostReading
	AgentSeen   time.Time
	AgentEver   bool
	AgentLate   bool
	AgentErrors map[string]string
	Recent      []compile.StoredEvent
	GivenMB     int // memory limits handed out
	OfMB        int
	Under       string // what follows an app's own label: .example.com
	GitHubReady bool   // a repository can be picked
	Setup       *setupGuide
	Hours       []time.Time // under the day of each app
}

// Apps counts what runs, for the page's first line.
func (d overviewData) Apps() (n int) {
	for _, p := range d.Projects {
		n += len(p.Lines) + len(p.Adopted)
	}
	return n
}

func (h *handler) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	b, snap, err := h.board(ctx, "")
	if err != nil {
		h.oops(w, "read the projects", err)
		return
	}
	d := overviewData{board: b, OfMB: h.AllocatableMB, Under: h.Base.Host("")}
	if h.GitHub != nil {
		_, err := h.GitHub.Credentials(ctx)
		d.GitHubReady = err == nil
	}
	if d.AgentSeen, d.AgentEver, err = h.DB.AgentLastSeen(ctx); err != nil {
		h.oops(w, "read the agent's status", err)
		return
	}
	d.AgentLate = time.Since(d.AgentSeen) > 3*time.Minute
	if st, err := h.DB.AgentStatus(ctx); err == nil {
		d.Host, d.AgentErrors = st.Host, st.Errors
		if d.Host != nil { // two folders on one disk are one disk
			d.Host.Disks = slices.CompactFunc(d.Host.Disks, func(a, b plan.DiskReading) bool { return a.Total == b.Total && a.Free == b.Free })
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		h.oops(w, "read the agent's status", err)
		return
	}
	if err := h.days(ctx, b); err != nil {
		h.oops(w, "read the last day", err)
		return
	}
	d.Hours = hours(time.Now())
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			versions := 0
			for _, v := range []*compile.Release{s.Stable, s.Candidate} {
				if v != nil {
					versions++
				}
			}
			d.GivenMB += versions * s.Copies() * compile.Memory(s, h.Base)
		}
	}
	if d.Recent, err = h.DB.RecentEvents(ctx, db.EventFilter{Limit: 6}); err != nil {
		h.oops(w, "read the activity", err)
		return
	}
	d.Setup = h.guide(r, snap, d.GitHubReady, !d.WatchSeen.IsZero())
	h.show(w, "overview", "Overview", "overview", d)
}

type domainRow struct {
	domains.Domain
	Record domains.Record
}

type projectData struct {
	boardProject
	Domains      []domainRow
	Cloudflare   bool
	StatusPage   bool
	Label        string // its name under the base domain
	Under        string // what follows it: .example.com
	DNSConnected bool
	HasPort      bool
	Runs         []db.Run
	Lite         bool
	Tab          string
	Hours        []time.Time
}

func (h *handler) project(w http.ResponseWriter, r *http.Request) {
	ctx, name := r.Context(), r.PathValue("p")
	b, snap, err := h.board(ctx, name)
	if err != nil {
		h.oops(w, "read the project", err)
		return
	}
	if len(b.Projects) == 0 {
		h.notFound(w, r, "There is no project called "+name+".")
		return
	}
	if err := h.days(ctx, b); err != nil {
		h.oops(w, "read the last day", err)
		return
	}
	d := projectData{boardProject: b.Projects[0], Lite: h.Lite, Tab: tabOf(r, "addresses", "settings"), Hours: hours(time.Now())}
	d.HasPort = slices.ContainsFunc(d.Lines, func(l line) bool { return !l.Worker })
	for _, p := range snap.Projects {
		if p.Name == name {
			d.Cloudflare, d.Label = p.Cloudflare, p.Label()
		}
	}
	if d.StatusPage, err = h.DB.StatusPage(ctx, name); err != nil {
		h.oops(w, "read the project", err)
		return
	}
	d.Under = h.Base.Host("")
	if h.DNS != nil {
		_, err := h.DNS.Client(ctx)
		d.DNSConnected = err == nil
	}
	// The API knows which DNS record each domain needs.
	code, body := h.call(r, http.MethodGet, "/v1/projects/"+name+"/domains", nil)
	if code != http.StatusOK {
		h.oops(w, "read the domains", errors.New(apiError(body)))
		return
	}
	if err := json.Unmarshal(body, &d.Domains); err != nil {
		h.oops(w, "read the domains", err)
		return
	}
	if d.Runs, err = h.DB.Runs(ctx, name, 6); err != nil {
		h.oops(w, "read the runs", err)
		return
	}
	h.show(w, "project", name, "overview", d)
}

type serviceData struct {
	line
	Service     compile.Service
	History     charts
	Learned     *ops.Learned
	SLO         *ops.SLO // nil: nothing serves yet, or visitors do not reach it
	SLOMode     string
	Held        bool // a release needs a reason
	MemoryMB    int
	Releases    []compile.ReleaseRecord
	Events      []compile.StoredEvent
	Steps       []step
	Policy      plan.ReleasePolicy
	ErrorLimit  float64 // the 5xx share that rolls the release back
	P95Limit    float64 // ms; 0 when the live version has no traffic to compare with
	EnvNames    []string
	Repo        string
	Branch      string
	GitHub      bool
	Lite        bool
	SelfProject bool
	Tab         string
	Hours       []time.Time
}

type step struct {
	Percent int
	Mode    string // done, now or ""
}

func (h *handler) service(w http.ResponseWriter, r *http.Request) {
	ctx, project, name := r.Context(), r.PathValue("p"), r.PathValue("s")
	b, snap, err := h.board(ctx, project)
	if err != nil {
		h.oops(w, "read the service", err)
		return
	}
	d := serviceData{Lite: h.Lite, GitHub: h.GitHub != nil, SelfProject: project == "zyphron" && name == "server",
		Tab: tabOf(r, "usage", "drills", "settings"), Hours: hours(time.Now())}
	found := false
	for _, p := range b.Projects {
		for _, l := range slices.Concat(p.Lines, p.Previews) {
			if l.Name == name {
				d.line, found = l, true
			}
		}
	}
	if !found {
		h.notFound(w, r, "There is no service called "+project+"/"+name+".")
		return
	}
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			if p.Name == project && s.Name == name {
				d.Service = s
			}
		}
	}
	if d.Tab == "" {
		own := board{Projects: []boardProject{{Name: project, Lines: []line{d.line}}}}
		if err := h.days(ctx, own); err != nil {
			h.oops(w, "read the last day", err)
			return
		}
		d.line = own.Projects[0].Lines[0]
	}
	d.MemoryMB = compile.Memory(d.Service, h.Base)
	for k := range d.Service.Env {
		d.EnvNames = append(d.EnvNames, k)
	}
	slices.Sort(d.EnvNames)
	d.Service.Env = nil // values never reach a template
	d.Policy = plan.DefaultReleasePolicy()
	if d.Service.Policy != nil {
		d.Policy = *d.Service.Policy
	}
	if d.Candidate != nil && d.Strategy == plan.StrategyCanary {
		for _, s := range d.Policy.CanarySteps {
			st := step{Percent: s}
			switch {
			case s < d.Weight:
				st.Mode = "done"
			case s == d.Weight:
				st.Mode = "now"
			}
			d.Steps = append(d.Steps, st)
		}
	}
	d.ErrorLimit = max(d.Policy.MaxErrorRate, d.Policy.ErrorRateFactor*d.Numbers["stable_error_rate"])
	if p95 := d.Numbers["stable_p95_ms"]; p95 > 0 {
		d.P95Limit = d.Policy.P95Factor*p95 + float64(d.Policy.P95SlackMS)
	}
	if d.Releases, err = h.DB.Releases(ctx, project, name); err != nil {
		h.oops(w, "read the releases", err)
		return
	}
	d.Releases = d.Releases[:min(len(d.Releases), 20)]
	if d.Events, err = h.DB.RecentEvents(ctx, db.EventFilter{Service: project + "-" + name, Limit: 15}); err != nil {
		h.oops(w, "read the activity", err)
		return
	}
	if d.Repo, d.Branch, err = h.DB.RepoFor(ctx, project, name); err != nil {
		h.oops(w, "read the repository", err)
		return
	}
	if d.Tab == "usage" {
		if d.History, err = h.history(r, plan.ServiceSubject(project+"-"+name), project+"/"+name); err != nil {
			h.oops(w, "read the measurements", err)
			return
		}
	}
	learned, err := api.LearnAll(ctx, h.DB, time.Now())
	if err != nil {
		h.oops(w, "read what was learned", err)
		return
	}
	if i := slices.IndexFunc(learned, func(l ops.Learned) bool { return l.Service == project+"-"+name }); i >= 0 {
		d.Learned = &learned[i]
	}
	slos, err := api.SLOs(ctx, h.DB, ops.SLOWindow, time.Now())
	if err != nil {
		h.oops(w, "read the error budget", err)
		return
	}
	if i := slices.IndexFunc(slos, func(s ops.SLO) bool { return s.Service == project+"-"+name }); i >= 0 {
		open, err := h.DB.OpenProblems(ctx)
		if err != nil {
			h.oops(w, "read the open problems", err)
			return
		}
		d.SLO, d.SLOMode = &slos[i], "go"
		d.Held = slos[i].Pace(ops.Troubled(open, slos[i].Service)) == ops.Wait
		if slos[i].Left <= 0 {
			d.SLOMode = "stop"
		} else if slos[i].Left < 0.25 {
			d.SLOMode = "wait"
		}
	}
	h.show(w, "service", project+"/"+name, "overview", d)
}

func (h *handler) runs(w http.ResponseWriter, r *http.Request) {
	runs, err := h.DB.Runs(r.Context(), r.URL.Query().Get("project"), 50)
	if err != nil {
		h.oops(w, "read the runs", err)
		return
	}
	h.show(w, "runs", "Builds", "activity", map[string]any{"Runs": runs, "Project": r.URL.Query().Get("project"), "Lite": h.Lite})
}

type runData struct {
	db.Run
	Active bool
}

func active(status string) bool { return status == "queued" || status == "running" }

func (h *handler) run(w http.ResponseWriter, r *http.Request) {
	run, err := h.DB.GetRun(r.Context(), r.PathValue("id"))
	if errors.Is(err, db.ErrNotFound) {
		h.notFound(w, r, "There is no run "+r.PathValue("id")+".")
		return
	}
	if err != nil {
		h.oops(w, "read the run", err)
		return
	}
	h.show(w, "run", "Build "+run.ID, "activity", runData{Run: run, Active: active(run.Status)})
}

const activityPage = 50

func (h *handler) activity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	f := db.EventFilter{Service: q.Get("service"), Kinds: q.Get("show"), Before: max(before, 0), Limit: activityPage + 1}
	evs, err := h.DB.RecentEvents(r.Context(), f)
	if err != nil {
		h.oops(w, "read the activity", err)
		return
	}
	var older int64
	if len(evs) > activityPage {
		evs = evs[:activityPage]
		older = evs[activityPage-1].Seq
	}
	h.show(w, "activity", "Activity", "activity", map[string]any{"Events": evs, "Older": older, "Show": f.Kinds, "Service": f.Service, "Before": f.Before})
}

type incidentsData struct {
	Report ops.Report
	Open   []ops.Incident
	Over   []ops.Incident
}

// incidents shows a month of problems with what was done about each.
func (h *handler) incidents(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	evs, err := h.DB.IncidentEvents(r.Context(), now.Add(-db.KeepEvents))
	if err != nil {
		h.oops(w, "read the incidents", err)
		return
	}
	d := incidentsData{Report: ops.Build(evs, nil, now.AddDate(0, 0, -7), now)}
	for _, i := range ops.Incidents(evs) {
		switch {
		case i.EndedAt == nil:
			d.Open = append(d.Open, i)
		case i.EndedAt.After(now.AddDate(0, 0, -30)) && len(d.Over) < 100:
			d.Over = append(d.Over, i)
		}
	}
	h.show(w, "incidents", "Incidents", "activity", d)
}

type settingsData struct {
	Passkeys   []db.Passkey
	Tokens     []db.Token
	URL        string
	Domain     string
	PublicIPs  []string
	Email      *mailconf.Settings // nil: nobody is emailed
	EmailHost  bool               // set in the settings file
	EmailOn    bool               // can be set up here
	Explain    *explain.Settings  // nil: no language model
	ExplainOn  bool
	Models     []explain.Provider
	Lite       bool
	GitHubOn   bool
	GitHubApp  string // slug, once set up
	GitHubURL  string
	AgentSeen  time.Time
	AgentEver  bool
	WatchSeen  time.Time
	WatchEver  bool
	OfMB       int
	DefaultMB  int
	Cloudflare dnsconn.Status
	DNSError   string // why the agent does not use it yet
}

func (h *handler) settings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d := settingsData{URL: h.URL, Domain: h.Base.Domain, Lite: h.Lite, GitHubOn: h.GitHub != nil,
		OfMB: h.AllocatableMB, DefaultMB: h.Base.DefaultMemoryMB}
	for _, ip := range h.Base.PublicIPs() {
		d.PublicIPs = append(d.PublicIPs, ip.String())
	}
	var err error
	if d.Passkeys, err = h.DB.Passkeys(ctx); err != nil {
		h.oops(w, "read the passkeys", err)
		return
	}
	if h.Email != nil {
		d.EmailOn, d.EmailHost = true, h.Email.OnHost != nil
		if d.Email, err = h.Email.Get(ctx); err != nil {
			h.Log.Error("read the email settings", "err", err)
		}
	}
	if h.Explain != nil {
		d.ExplainOn, d.Models = true, explain.Providers()
		if d.Explain, err = h.Explain.Get(ctx); err != nil {
			h.Log.Error("read the language model's settings", "err", err)
		}
	}
	if d.Tokens, err = h.DB.Tokens(ctx); err != nil {
		h.oops(w, "read the tokens", err)
		return
	}
	if h.GitHub != nil {
		if c, err := h.GitHub.Credentials(ctx); err == nil {
			d.GitHubApp, d.GitHubURL = c.Slug, strings.TrimRight(c.HTMLURL, "/")+"/installations/new"
		}
	}
	if h.DNS != nil {
		if d.Cloudflare, err = h.DNS.Status(ctx); err != nil {
			h.oops(w, "read the Cloudflare connection", err)
			return
		}
	}
	if st, err := h.DB.AgentStatus(ctx); err == nil {
		d.DNSError = st.Errors["dns"]
	}
	if d.AgentSeen, d.AgentEver, err = h.DB.AgentLastSeen(ctx); err != nil {
		h.oops(w, "read the agent's status", err)
		return
	}
	if d.WatchSeen, d.WatchEver, err = h.DB.WatchLastSeen(ctx); err != nil {
		h.oops(w, "read the outside monitor's status", err)
		return
	}
	h.show(w, "settings", "Settings", "settings", d)
}

// ---- live updates ----

// stream tells the page when something changed; the page then asks for itself
// again. Events are named, so a browser reconnects on its own.
func (h *handler) stream(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := h.streamContext(r)
	defer cancel()
	send, ok := sse(w)
	if !ok {
		return
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	last, _ := h.DB.ChangeMark(ctx)
	send("", "ready", "")
	for beat := 1; ; beat++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		mark, err := h.DB.ChangeMark(ctx)
		switch {
		case err == nil && mark != last:
			last = mark
			send("", "changed", "")
		case beat%10 == 0:
			send("", "beat", "") // keeps proxies from closing a quiet stream
		}
	}
}

// runLogs streams a run's output from the last line the page has seen until
// the run ends.
func (h *handler) runLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	after, _ := strconv.ParseInt(cmp.Or(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("after")), 10, 64)
	ctx, cancel := h.streamContext(r)
	defer cancel()
	if _, err := h.DB.GetRun(ctx, id); err != nil {
		http.NotFound(w, r)
		return
	}
	send, ok := sse(w)
	if !ok {
		return
	}
	for {
		// Read the status first: output stored before a run ended is then
		// always read after it.
		run, err := h.DB.GetRun(ctx, id)
		if err != nil {
			return
		}
		chunks, err := h.DB.RunLogs(ctx, id, after)
		if err != nil {
			return
		}
		for _, c := range chunks {
			after = c.Seq
			b, _ := json.Marshal(map[string]string{"step": c.Step, "text": strings.ToValidUTF8(string(c.Data), "\uFFFD")})
			send(strconv.FormatInt(c.Seq, 10), "log", string(b))
		}
		if len(chunks) > 0 {
			continue
		}
		if !active(run.Status) {
			send("", "end", "")
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func sse(w http.ResponseWriter) (func(id, event, data string), bool) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return nil, false
	}
	return func(id, event, data string) {
		if id != "" {
			_, _ = fmt.Fprintf(w, "id: %s\n", id)
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		_ = rc.Flush()
	}, true
}

// icon draws a Lucide icon from the sprite.
func icon(name string) template.HTML {
	return template.HTML(`<svg class="icon" aria-hidden="true"><use href="/static/icons.svg#` + template.HTMLEscapeString(name) + `"/></svg>`) //nolint:gosec // names come from the templates
}
