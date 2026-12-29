// Package compile turns the server's model (projects, services, releases) into
// the plan the agent applies. It is pure: the database builds a Snapshot.
package compile

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// Errors of the model, shared by the store and the API.
var (
	ErrExists   = errors.New("already exists")
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid")
)

// Base is install-wide configuration.
type Base struct {
	Domain          string       // base domain, e.g. zyphron.example; "" uses sslip.io names under PublicIP
	PublicIP        netip.Addr   // the server's public address (quick start without a domain)
	OtherIPs        []netip.Addr // its further public addresses (dual stack): custom domains may point at any
	Network         string       // Caddy's network; each project gets its own next to it (ProjectNetwork)
	DefaultMemoryMB int          // memory limit for services that set none
	Dashboard       string       // the public host of Zyphron's own server; "" keeps it private
	Self            SelfHost     // the host side of Zyphron's own server container (zero: an install's defaults)
}

// SelfHost is where Zyphron's server container finds the host: its config
// and secrets, checkouts, BuildKit's socket, the networks it joins besides the
// app network, and its database. Empty fields take an install's defaults.
type SelfHost struct {
	ConfigDir   string   // mounted read-only at /etc/zyphron (default /etc/zyphron)
	SourcesDir  string   // default /var/lib/zyphron/sources
	BuildKitDir string   // default /run/zyphron/buildkit
	Networks    []string // default zyphron-db, zyphron-build
	DB          string   // Postgres URL without the password; the service's ZYPHRON_DB env wins
}

func (h SelfHost) withDefaults() SelfHost {
	or := func(v, d string) string {
		if v == "" {
			return d
		}
		return v
	}
	h.ConfigDir = or(h.ConfigDir, "/etc/zyphron")
	h.SourcesDir = or(h.SourcesDir, "/var/lib/zyphron/sources")
	h.BuildKitDir = or(h.BuildKitDir, "/run/zyphron/buildkit")
	h.DB = or(h.DB, "postgres://zyphron@zyphron-postgres:5432/zyphron?sslmode=disable")
	if h.Networks == nil {
		h.Networks = []string{"zyphron-db", "zyphron-build"}
	}
	return h
}

// PublicIPs is every public address of the server (none when unknown).
func (b Base) PublicIPs() []netip.Addr {
	if !b.PublicIP.IsValid() {
		return nil
	}
	return append([]netip.Addr{b.PublicIP}, b.OtherIPs...)
}

// Host is label one level under the base domain, or, without one, under the
// server's IP on sslip.io (shop.203-0-113-7.sslip.io), which resolves without
// any DNS set up.
func (b Base) Host(label string) string {
	if b.Domain != "" || !b.PublicIP.IsValid() {
		return label + "." + b.Domain
	}
	ip := b.PublicIP.Unmap().String()
	return label + "." + strings.NewReplacer(".", "-", ":", "-").Replace(ip) + ".sslip.io"
}

// Snapshot is the model at one moment.
type Snapshot struct {
	Projects []Project
}

// Project groups services; its Label is the first label of its hostnames.
type Project struct {
	Name       string
	Subdomain  string    // its label under the base domain; "" for its name
	Cloudflare bool      // behind Cloudflare's proxy (zyphron projects cloudflare)
	Services   []Service // in creation order
	Main       string    // the service that has the bare project name (see barer)
	// Adopted are containers Zyphron did not create (design §7.17).
	Adopted []plan.Adopted
}

// Label is the project's name in its hosts.
func (p Project) Label() string {
	if p.Subdomain != "" {
		return p.Subdomain
	}
	return p.Name
}

// Service is a deployable app with its releases.
type Service struct {
	Name           string
	Port           int       // 0: a worker, no route
	Replicas       int       // the least there are
	MaxReplicas    int       // the most the load may ask for; 0: it does not scale
	Scaled         int       // what the load asks for now
	ScaledAt       time.Time // since when
	CreatedAt      time.Time
	LearnSince     time.Time // what it taught before is forgotten
	Strategy       string
	Policy         *plan.ReleasePolicy // nil: the spec defaults
	Env            map[string]string
	MemoryMB       int     // 0: the stack's default
	CPUs           float64 // 0: the stack's default
	MaxMemoryMB    int     // the OOM rule raises memory up to this; 0: MaxMemory's default
	Stack          string  // the framework its build detected ("" for a Dockerfile)
	HealthPath     string
	Domains        []string        // custom domains that are routed (verified, or failing in their grace)
	ReleaseCommand []string        // runs before the candidate takes traffic
	Volumes        []plan.Mount    // mounted into every version (never into previews)
	Command        []string        // overrides the image's command; nil keeps it
	Networks       []string        // joined besides the project's network (never by previews); "project:<name>" links to another project's
	Cron           []plan.CronJob  // run by the agent in the stable version (never by previews)
	HTTP           *plan.HTTPRules // header rules and redirects of its hosts (never of previews'); live, not per release
	SLO            float64         // percent of requests it promises to answer; 0: not set
	NoHeal         bool            // the agent does not restart a copy that stops answering
	RequireTests   bool            // pipelines deploy only with passing tests
	PreviewPR      int             // a pull request's preview: its number (0: not a preview)
	PreviewOf      string          // a preview's production service
	Stable         *Release        // last promoted release
	Candidate      *Release        // release in progress
	Action         string
	ActionRevision int64
}

// Copies is how many copies of each version run now.
func (s Service) Copies() int {
	return max(s.Replicas, min(s.Scaled, s.MaxReplicas), 1)
}

// Release is one built image of a service.
type Release struct {
	ID       string
	Image    string
	Strategy string // this deploy's strategy; "" uses the service's
}

// ReleaseRecord is a release as the API lists it.
type ReleaseRecord struct {
	ID         string          `json:"id"`
	Image      string          `json:"image"`
	Strategy   string          `json:"strategy,omitempty"`
	Status     string          `json:"status"`
	CreatedAt  time.Time       `json:"created_at"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
	Summary    json.RawMessage `json:"summary,omitempty"`
}

// StoredEvent is an agent event with the server's cursor.
type StoredEvent struct {
	Seq int64 `json:"seq"`
	release.Event
}

// Compile builds the agent's plan. A host two routes would share goes to the
// first (see HostClashes).
func Compile(snap Snapshot, base Base) plan.Plan {
	p, _ := compile(snap, base)
	return p
}

// Clash is a generated host two services would share: Kept routes it.
type Clash struct{ Host, Kept, Dropped string }

// HostOwner is what already answers at host, or would once it is deployed: a
// project (its address) or a service. "" when nothing does. except is a project
// to leave out.
func HostOwner(snap Snapshot, base Base, host, except string) string {
	for _, p := range snap.Projects {
		if p.Name == except {
			continue
		}
		if base.Host(p.Label()) == host {
			return "project " + p.Name
		}
		for _, s := range p.Services {
			if s.PreviewPR == 0 && base.Host(s.Name+"-"+p.Label()) == host {
				return p.Name + "/" + s.Name
			}
		}
	}
	return ""
}

// HostClashes lists the hosts Compile gives to one service and not another.
func HostClashes(snap Snapshot, base Base) []Clash {
	_, c := compile(snap, base)
	return c
}

func compile(snap Snapshot, base Base) (plan.Plan, []Clash) {
	p := plan.Plan{Networks: []string{base.Network}}
	var clashes []Clash
	owner := map[string]string{}
	use := func(network string) string {
		if network != "" && !slices.Contains(p.ProjectNetworks, network) {
			p.ProjectNetworks = append(p.ProjectNetworks, network)
		}
		return network
	}
	for _, proj := range snap.Projects {
		for _, a := range proj.Adopted {
			a.Project = proj.Name
			a.Networks = []string{use(base.ProjectNetwork(proj.Name))}
			p.Adopted = append(p.Adopted, a)
		}
		bare := barer(proj)
		for _, s := range proj.Services {
			if s.Stable == nil && s.Candidate == nil {
				continue // nothing built yet
			}
			self := proj.Name == SelfProject && s.Name == SelfService
			network := base.ProjectNetwork(proj.Name)
			switch {
			case s.PreviewPR != 0:
				s.ReleaseCommand = nil // a preview never runs migrations
				// Nor does it reach production: anyone who can open a pull request runs code in it.
				network, s.Networks = base.PreviewNetwork(proj.Name), nil
				s.HTTP = nil
			case self:
				network = base.Network // no app shares Caddy's own network
			}
			if !self {
				use(network)
			}
			ps := plan.Service{Project: proj.Name, Name: s.Name, Port: s.Port, Replicas: s.Copies(), HealthPath: s.HealthPath,
				Strategy: s.Strategy, Action: s.Action, ActionRevision: s.ActionRevision, NoHeal: s.NoHeal}
			if s.Copies() != s.Replicas && ps.Strategy == "" { // growing is no reason to release in another way
				ps.Strategy = plan.Service{Replicas: s.Replicas}.EffectiveStrategy()
			}
			if s.PreviewPR == 0 {
				ps.Cron = slices.Clone(s.Cron)
			}
			pol := plan.DefaultReleasePolicy()
			if s.Policy != nil {
				pol = *s.Policy
			}
			ps.Release = &pol
			if s.Stable != nil {
				ps.Stable = version(s, *s.Stable, base, network, nil)
			}
			if s.Candidate != nil {
				ps.Candidate = version(s, *s.Candidate, base, network, s.ReleaseCommand)
				if s.Candidate.Strategy != "" {
					ps.Strategy = s.Candidate.Strategy
				}
			}
			if self {
				ps.SelfDeploy, ps.Strategy = true, plan.StrategyBlueGreen
				for _, v := range []*plan.Version{ps.Stable, ps.Candidate} {
					if v != nil {
						serverContainer(&v.Container, v.ReleaseID, s.Port, base.Self)
					}
				}
			}
			p.Services = append(p.Services, ps)
			if s.Port == 0 {
				continue
			}
			var hosts []string
			if s.PreviewPR != 0 {
				hosts = []string{PreviewHost(proj, Service{Name: s.PreviewOf}, s.PreviewPR, base)}
			} else {
				label := s.Name + "-" + proj.Label()
				if s.Name == bare {
					label = proj.Label()
				}
				hosts = append([]string{base.Host(label)}, s.Domains...)
				if self && base.Domain != "" {
					hosts = append(hosts, base.Domain) // the base domain itself serves Zyphron
				}
			}
			kept := hosts[:0:0]
			for _, h := range hosts {
				if o, taken := owner[h]; taken && o != ps.ID() {
					clashes = append(clashes, Clash{Host: h, Kept: o, Dropped: ps.ID()})
					continue
				}
				owner[h] = ps.ID()
				kept = append(kept, h)
			}
			if len(kept) == 0 {
				continue
			}
			p.Routes = append(p.Routes, plan.Route{Hosts: kept, HealthPath: s.HealthPath, Cloudflare: proj.Cloudflare, Internal: self, HTTP: s.HTTP,
				Preview:   s.PreviewPR != 0,
				Upstreams: []plan.Upstream{{Service: ps.ID(), Port: s.Port, Weight: 1}}})
		}
	}
	return p, clashes
}

// ProjectNetwork is the network of project's production containers.
//
// It sorts after Network on purpose: Docker gives a container on several
// networks its default route (and published ports) on the first by name, and
// Caddy's must stay on its own network.
func (b Base) ProjectNetwork(project string) string { return b.derived("app", project) }

// PreviewNetwork is the network of project's pull request previews.
func (b Base) PreviewNetwork(project string) string { return b.derived("preview", project) }

func (b Base) derived(kind, project string) string {
	if b.Network == "" {
		return ""
	}
	return b.Network + "-" + kind + "-" + project
}

// linkPrefix marks a service network that is another project's.
const linkPrefix = "project:"

// CheckLinks refuses a service linked to a project that does not exist.
func CheckLinks(snap Snapshot, s Service) error {
	for _, n := range s.Networks {
		name, ok := strings.CutPrefix(n, linkPrefix)
		if ok && !slices.ContainsFunc(snap.Projects, func(p Project) bool { return p.Name == name }) {
			return fmt.Errorf("%w: network %s: no project %q", ErrInvalid, n, name)
		}
	}
	return nil
}

// networksOf is a version's networks: its own, then the service's further ones.
func networksOf(s Service, base Base, network string) []string {
	out := []string{network}
	for _, n := range s.Networks {
		if other, ok := strings.CutPrefix(n, linkPrefix); ok {
			n = base.ProjectNetwork(other)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

func version(s Service, r Release, base Base, network string, cmd []string) *plan.Version {
	return &plan.Version{ReleaseID: r.ID, ReleaseCommand: cmd, Container: plan.Container{
		Image: r.Image, Env: maps.Clone(s.Env), Networks: networksOf(s, base, network),
		Volumes: slices.Clone(s.Volumes), Command: slices.Clone(s.Command),
		MemoryMB: memory(s, base), CPUs: cpus(s), Restart: "unless-stopped",
	}}
}

type limits struct {
	memoryMB int
	cpus     float64
}

// stackLimits are the limits of a service that sets none, by the framework its
// build detected (internal/build). Others get the server's default memory and
// one CPU.
var stackLimits = func() map[string]limits {
	m := map[string]limits{"go": {256, 0.5}, "static": {256, 0.5}}
	for _, js := range []string{"node", "bun", "express", "fastify", "nestjs", "nextjs", "nuxt", "sveltekit"} {
		m[js] = limits{512, 0.5}
	}
	for _, py := range []string{"django", "fastapi", "flask"} {
		m[py] = limits{512, 0.5}
	}
	return m
}()

func memory(s Service, base Base) int {
	if s.MemoryMB > 0 {
		return s.MemoryMB
	}
	if l, ok := stackLimits[s.Stack]; ok {
		return l.memoryMB
	}
	return base.DefaultMemoryMB
}

func cpus(s Service) float64 {
	if s.CPUs > 0 {
		return s.CPUs
	}
	if l, ok := stackLimits[s.Stack]; ok {
		return l.cpus
	}
	return 1
}

// CPUs is the CPU limit a service's containers get.
func CPUs(s Service) float64 { return cpus(s) }

// Memory is the memory limit a service's containers get.
func Memory(s Service, base Base) int { return memory(s, base) }

// MaxMemory is how far the OOM rule may raise s: its own max, or 4x its
// limit, capped at allocatableMB (0: no cap).
func MaxMemory(s Service, base Base, allocatableMB int) int {
	if s.MaxMemoryMB > 0 {
		return s.MaxMemoryMB
	}
	m := 4 * memory(s, base)
	if allocatableMB > 0 {
		m = min(m, allocatableMB)
	}
	return m
}

// footprint is the memory a service holds now: each running version's replicas.
func footprint(s Service, base Base) int {
	versions := 0
	if s.Stable != nil {
		versions++
	}
	if s.Candidate != nil {
		versions++
	}
	return versions * s.Copies() * memory(s, base)
}

// Admit refuses a deploy of next (a new or changed service in project) when the
// memory limits of everything running, plus next's new version, would exceed
// allocatableMB (spec §7.12). The service's running version counts too: during a
// release both run.
func Admit(snap Snapshot, project string, next Service, allocatableMB int, base Base) error {
	need := next.Copies() * memory(next, base)
	for _, proj := range snap.Projects {
		for _, s := range proj.Services {
			if proj.Name == project && s.Name == next.Name {
				// Its new version replaces a candidate in progress, not the stable.
				s.Candidate = nil
			}
			need += footprint(s, base)
		}
	}
	if need > allocatableMB {
		return fmt.Errorf("not enough memory: this deploy needs %d MB of limits in all (running services plus the new version), the server can allocate %d MB; lower a memory limit or free memory", need, allocatableMB)
	}
	return nil
}

// Fits refuses a change to running services (replicas, memory) when the memory
// limits of everything running would exceed allocatableMB.
func Fits(snap Snapshot, allocatableMB int, base Base) error {
	need := 0
	for _, proj := range snap.Projects {
		for _, s := range proj.Services {
			need += footprint(s, base)
		}
	}
	if need > allocatableMB {
		return fmt.Errorf("not enough memory: running services would need %d MB of limits, the server can allocate %d MB; lower replicas or a memory limit, or free memory", need, allocatableMB)
	}
	return nil
}

// Room refuses copies the load asks for when, with them, no room would be left to
// release the largest service there is: a release runs the old and new version.
func Room(snap Snapshot, allocatableMB int, base Base) error {
	need, largest := 0, 0
	for _, proj := range snap.Projects {
		for _, s := range proj.Services {
			need += footprint(s, base)
			if s.PreviewPR == 0 && s.Candidate == nil && s.Stable != nil {
				largest = max(largest, s.Copies()*memory(s, base))
			}
		}
	}
	if need+largest > allocatableMB {
		return fmt.Errorf("the memory left is kept for releases (%d MB of limits in use, %d MB for the largest release, %d MB to hand out)", need, largest, allocatableMB)
	}
	return nil
}

// PreviewLimit is how many previews a project keeps; a newer one evicts the oldest.
const PreviewLimit = 3

var reservedRe = regexp.MustCompile(`^pr[0-9]+-`)

// Reserved reports whether name is kept for previews (pr<n>-...).
func Reserved(name string) bool { return reservedRe.MatchString(name) }

var reservedHostRe = regexp.MustCompile(`^pr-[0-9]+(-|$)`)

// ReservedHost reports whether a project or service name would make a host
// that looks like a preview's (pr-<n>-...), which a pull request can claim.
func ReservedHost(name string) bool { return reservedHostRe.MatchString(name) }

// PreviewName is the service name of service's preview for pull request pr.
func PreviewName(service string, pr int) string { return fmt.Sprintf("pr%d-%s", pr, service) }

// barer is the project's service that has the bare project name: Main while it
// is routed, so that deploying another service never takes the address away from
// a live one. Else the first that is live, or else the first being released.
func barer(proj Project) string {
	live, releasing := "", ""
	for _, s := range proj.Services {
		if s.PreviewPR != 0 || s.Port == 0 || (s.Stable == nil && s.Candidate == nil) {
			continue
		}
		if s.Name == proj.Main {
			return s.Name
		}
		if live == "" && s.Stable != nil {
			live = s.Name
		}
		if releasing == "" {
			releasing = s.Name
		}
	}
	return cmp.Or(live, releasing)
}

// OwnHosts are the names under the base domain a project answers at: its own, and
// those of its other services that are routed. Previews are left out.
func OwnHosts(proj Project, base Base) []string {
	if base.Domain == "" {
		return nil
	}
	out, bare := []string{base.Host(proj.Label())}, barer(proj)
	for _, s := range proj.Services {
		if s.PreviewPR == 0 && s.Port != 0 && s.Name != bare && (s.Stable != nil || s.Candidate != nil) {
			out = append(out, base.Host(s.Name+"-"+proj.Label()))
		}
	}
	return out
}

// PreviewHost is the hostname of of's preview for pull request pr, one label
// under the base domain: pr-<n>-<project> for the service with the bare
// project name, pr-<n>-<service>-<project> for the others.
func PreviewHost(proj Project, of Service, pr int, base Base) string {
	if b := barer(proj); b == "" || b == of.Name {
		return base.Host(fmt.Sprintf("pr-%d-%s", pr, proj.Label()))
	}
	return base.Host(fmt.Sprintf("pr-%d-%s-%s", pr, of.Name, proj.Label()))
}

// PreviewsToEvict returns the project's oldest previews beyond limit.
func PreviewsToEvict(proj Project, limit int) []string {
	var previews []string
	for _, s := range proj.Services { // creation order: oldest first
		if s.PreviewPR != 0 {
			previews = append(previews, s.Name)
		}
	}
	if len(previews) <= limit {
		return nil
	}
	return previews[:len(previews)-limit]
}

// Zyphron's own server is the service SelfService of project SelfProject.
const (
	SelfProject = "zyphron"
	SelfService = "server"
)

// checkHealthPath refuses a path that no request can be made for. Caddy would
// not take a configuration with one, and with that no other change either.
func checkHealthPath(p string) error {
	if p == "" {
		return nil
	}
	_, err := url.ParseRequestURI(p)
	if err != nil || p[0] != '/' || strings.HasPrefix(p, "//") || strings.ContainsFunc(p, func(r rune) bool { return r <= ' ' || r == '#' || r == 0x7f }) {
		return fmt.Errorf("%w: health_path %q: want a path that starts with / , like /healthz", ErrInvalid, p)
	}
	return nil
}

// CheckService refuses settings Zyphron's own server cannot take: it releases
// blue-green, one replica (the agent keeps the previous one warm to switch
// back), and its migrations run at its own start, never as a release command.
func CheckService(project string, s Service) error {
	if err := s.HTTP.Validate(); err != nil { // also of a worker, whose route the plan check never sees
		return fmt.Errorf("%w: http: %v", ErrInvalid, err)
	}
	if err := checkHealthPath(s.HealthPath); err != nil {
		return err
	}
	if s.SLO != 0 && (s.SLO < 90 || s.SLO > 99.99) {
		return fmt.Errorf("%w: the share of requests to answer (slo) is 90 to 99.99 percent, or 0 for none", ErrInvalid)
	}
	if s.MaxReplicas != 0 {
		switch {
		case s.MaxReplicas < max(s.Replicas, 1) || s.MaxReplicas > 20:
			return fmt.Errorf("%w: the most copies (max_replicas) are 20 and not fewer than the %d it always has, or 0 not to scale", ErrInvalid, max(s.Replicas, 1))
		case s.Port == 0:
			return fmt.Errorf("%w: a worker is not scaled by load: two of them may do the same work twice", ErrInvalid)
		case len(s.Volumes) > 0:
			return fmt.Errorf("%w: a service with volumes is not scaled by load: its copies would write to the same files", ErrInvalid)
		case project == SelfProject && s.Name == SelfService:
			return fmt.Errorf("%w: zyphron/server runs one replica", ErrInvalid)
		}
	}
	if project != SelfProject || s.Name != SelfService {
		for _, n := range s.Networks {
			if strings.HasPrefix(n, "zyphron") {
				return fmt.Errorf("%w: network %s is Zyphron's own (its database, builds or edge, or a project's; to reach another project use project:<name>)", ErrInvalid, n)
			}
		}
		return nil
	}
	switch {
	case s.Strategy != "" && s.Strategy != plan.StrategyBlueGreen:
		return fmt.Errorf("%w: zyphron/server releases blue-green only, so the agent can switch back to the previous server", ErrInvalid)
	case s.Replicas > 1:
		return fmt.Errorf("%w: zyphron/server runs one replica (Postgres and the agent's long-poll expect one server)", ErrInvalid)
	case len(s.ReleaseCommand) > 0:
		return fmt.Errorf("%w: zyphron/server takes no release command: it migrates its schema itself at start", ErrInvalid)
	}
	return nil
}

// serverContainer is what Zyphron's own server needs in a container: Postgres
// and the registry on their networks (apps never join them), BuildKit's socket
// and the checkout directory it shares with the agent, and /etc/zyphron (its
// secrets and settings, read-only). Its other settings come from the
// service's env (ZYPHRON_DOMAIN, ZYPHRON_PUBLIC_IP, mail, ...).
func serverContainer(c *plan.Container, releaseID string, port int, h SelfHost) {
	h = h.withDefaults()
	c.Networks = append(c.Networks, h.Networks...)
	// The database comes from env (ZYPHRON_DB), so it can be set per service;
	// a running version keeps the env it started with.
	if c.Env == nil {
		c.Env = map[string]string{}
	}
	if c.Env["ZYPHRON_DB"] == "" {
		c.Env["ZYPHRON_DB"] = h.DB
	}
	// The server stamps its answers with its release, so the keeper knows a
	// long-poll was answered by the new server and not the previous one.
	c.Env["ZYPHRON_SELF_RELEASE"] = releaseID
	c.Command = []string{"--listen", fmt.Sprintf("0.0.0.0:%d", port),
		"--db-password-file", "/etc/zyphron/secrets/postgres-password",
		"--registry", "http://zyphron-registry:5000"}
	c.Volumes = append(c.Volumes,
		plan.Mount{Source: h.ConfigDir, Target: "/etc/zyphron", ReadOnly: true},
		plan.Mount{Source: h.SourcesDir, Target: "/var/lib/zyphron/sources"},
		plan.Mount{Source: h.BuildKitDir, Target: "/run/zyphron/buildkit"})
}
