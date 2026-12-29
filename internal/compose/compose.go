// Package compose proposes how a running Compose project moves into Zyphron
// (design §8): stateless containers become services running the same image,
// env, volumes and networks; stateful ones are adopted and never restarted.
// It reads what Docker runs, not the Compose files, so interpolation, env
// files and overrides are already resolved.
package compose

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Labels Compose puts on its containers.
const (
	LabelProject    = "com.docker.compose.project"
	LabelService    = "com.docker.compose.service"
	LabelWorkingDir = "com.docker.compose.project.working_dir"
	LabelOneOff     = "com.docker.compose.oneoff"
)

// Found is a container of the Compose project and its image's own defaults.
type Found struct {
	// Named in JSON: both have an Image.
	runtime.Inspected `json:"container"`
	Image             runtime.ImageDefaults `json:"image"`
	UsedMB            int                   `json:"used_mb,omitempty"` // memory it uses, when it has no limit
}

// Overrides are the owner's decisions, by Compose service or container name.
type Overrides struct {
	Adopt   []string `json:"adopt,omitempty"`   // adopt these even if they look stateless
	Service []string `json:"service,omitempty"` // move these as services even if they look stateful
}

// Proposal is what an import would do.
type Proposal struct {
	Project  string
	Services []Service
	Adopt    []Adopt
	Notes    []string // what the owner should know before applying
	Unknown  []string // names in the overrides that no container has
}

// Service is a stateless container moved in as a Zyphron service.
type Service struct {
	Name      string // Zyphron service name
	Container string // the container it replaces
	Image     string // the exact image the container runs (its id)
	Port      int    // 0: a worker
	Env       map[string]string
	Command   []string // nil: the image's
	Volumes   []plan.Mount
	Networks  []string
	MemoryMB  int
	CPUs      float64
	Replicas  int // more than one: Compose ran as many
}

// Adopt is a container adopted as it is.
type Adopt struct {
	Container string
	Service   string // its Compose service
	Why       string
}

// stateful are images whose data lives in the container's volumes: they are
// adopted, never run twice side by side.
var stateful = map[string]bool{
	"postgres": true, "postgresql": true, "postgis": true, "timescaledb": true, "mysql": true, "mariadb": true,
	"mongo": true, "mongodb": true, "redis": true, "valkey": true, "keydb": true, "minio": true, "garage": true,
	"clickhouse-server": true, "clickhouse": true, "elasticsearch": true, "opensearch": true, "rabbitmq": true,
	"nats": true, "pgvector": true, "timescaledb-ha": true, "mysql-server": true, "percona": true, "percona-server": true, "server": true, "supabase-postgres": true,
	"dragonfly": true, "meilisearch": true, "qdrant": true, "weaviate": true, "typesense": true, "neo4j": true, "couchdb": true, "scylla": true, "questdb": true, "surrealdb": true, "redis-stack-server": true, "redis-stack": true,
	"mongodb-community-server": true, "nats-streaming": true, "redpanda": true, "victoria-metrics": true, "etcd": true, "influxdb": true, "cockroach": true, "cassandra": true, "zookeeper": true, "kafka": true,
}

// A database under a name of its own (built on the usual image, say) shows in
// the variables its image sets and in where it keeps its data.
var (
	databaseEnv = []string{"PGDATA", "PG_MAJOR", "MYSQL_MAJOR", "MYSQL_VERSION", "MARIADB_VERSION", "MONGO_VERSION", "MONGO_MAJOR", "REDIS_VERSION",
		"VALKEY_VERSION", "RABBITMQ_VERSION", "MSSQL_PID", "MSSQL_SA_PASSWORD"}
	databaseDirs = []string{"/var/lib/postgresql", "/bitnami/postgresql", "/home/postgres/pgdata", "/var/lib/mysql", "/data/db", "/var/lib/mongodb",
		"/var/lib/redis", "/var/opt/mssql", "/var/lib/clickhouse", "/var/lib/rabbitmq", "/usr/share/elasticsearch/data", "/usr/share/opensearch/data",
		"/var/lib/influxdb", "/var/lib/influxdb2", "/var/lib/cassandra", "/bitnami/mysql", "/bitnami/mariadb", "/bitnami/mongodb", "/bitnami/redis"}
)

// database says why c looks like one ("" when it does not).
func database(c Found) string {
	base := imageBase(c.Inspected.Image)
	if base == "server" && !strings.Contains(c.Inspected.Image, "mssql") {
		base = ""
	}
	if stateful[base] {
		return base + " keeps its data in the container's volumes"
	}
	for _, kv := range c.Image.Env {
		if k, _, _ := strings.Cut(kv, "="); slices.Contains(databaseEnv, k) {
			return "its image is a database's (it sets " + k + "): two of them on the same data destroy it"
		}
	}
	for _, m := range c.Mounts {
		to := mount(m).Target
		for _, d := range databaseDirs {
			if to == d || strings.HasPrefix(to, d+"/") {
				return "it keeps a database in " + to + ": two of them on the same data destroy it"
			}
		}
	}
	return ""
}

// memory is a limit for a container that has none: room to grow over what it
// uses now.
func memory(used int) int {
	return max(512, (used*2+127)/128*128)
}

// Propose decides, for each container of a Compose project, whether it moves
// as a service or is adopted.
func Propose(project string, cs []Found, o Overrides) Proposal {
	p := Proposal{Project: project}
	slices.SortFunc(cs, func(a, b Found) int { return strings.Compare(a.Name, b.Name) })
	for _, n := range slices.Concat(o.Adopt, o.Service) {
		if !slices.ContainsFunc(cs, func(c Found) bool { return n == c.Name || n == c.Labels[LabelService] }) && !slices.Contains(p.Unknown, n) {
			p.Unknown = append(p.Unknown, n)
		}
	}
	copies := map[string]int{} // image and Compose service: its place in p.Services
	for _, c := range cs {
		svc := c.Labels[LabelService]
		if svc == "" {
			svc = c.Name // started by hand
		}
		named := func(list []string) bool { return slices.Contains(list, svc) || slices.Contains(list, c.Name) }
		if !c.Running {
			p.Notes = append(p.Notes, fmt.Sprintf("%s is not running: left out (start it and import again to include it)", c.Name))
			continue
		}
		adopt := func(why string) { p.Adopt = append(p.Adopt, Adopt{Container: c.Name, Service: svc, Why: why}) }
		// One more container of a service that was scaled up.
		same := c.Labels[LabelService] + "\x00" + c.ImageID
		if i, ok := copies[same]; ok && c.Labels[LabelService] != "" && !named(o.Adopt) {
			s := &p.Services[i]
			s.Replicas, s.Container = max(s.Replicas, 1)+1, s.Container+", "+c.Name
			continue
		}
		why := database(c)
		switch {
		case named(o.Adopt):
			adopt("you asked to adopt it")
			continue
		case why != "" && !named(o.Service):
			adopt(why)
			continue
		case !slices.Equal(c.Entrypoint, c.Image.Entrypoint):
			adopt(fmt.Sprintf("its entrypoint was changed (%v), which a Zyphron service cannot express", c.Entrypoint))
			continue
		}
		// A copy without these would run as another user, in another place or
		// with less than it needs: never drop one silently.
		special := slices.Clone(c.Special)
		if c.User != c.Image.User {
			special = append(special, fmt.Sprintf("user %q", c.User))
		}
		if c.WorkingDir != c.Image.WorkingDir {
			special = append(special, fmt.Sprintf("working_dir %q", c.WorkingDir))
		}
		if c.StopSignal != "" && c.StopSignal != c.Image.StopSignal {
			special = append(special, "stop_signal "+c.StopSignal)
		}
		if len(special) > 0 {
			if !named(o.Service) {
				adopt("a Zyphron service cannot express its " + strings.Join(special, ", "))
				continue
			}
			p.Notes = append(p.Notes, fmt.Sprintf("%s becomes a service as you asked, WITHOUT its %s", c.Name, strings.Join(special, ", ")))
		}
		lost := slices.Clone(c.Lost)
		if len(c.HealthTest) > 0 && !slices.Equal(c.HealthTest, c.Image.Health) {
			lost = append(lost, "healthcheck (Zyphron asks its port instead; a health path can be set)")
		}
		if len(lost) > 0 {
			p.Notes = append(p.Notes, fmt.Sprintf("%s: its service runs without its %s", c.Name, strings.Join(lost, ", ")))
		}
		name := serviceName(svc)
		for i := 2; slices.ContainsFunc(p.Services, func(s Service) bool { return s.Name == name }); i++ {
			end := fmt.Sprintf("-%d", i)
			name = strings.TrimRight(serviceName(svc)[:min(len(serviceName(svc)), 24-len(end))], "-") + end
		}
		if c.MemoryMB == 0 {
			uses := ""
			if c.UsedMB > 0 {
				uses = fmt.Sprintf(" (it uses %d MB now)", c.UsedMB)
			}
			c.MemoryMB = memory(c.UsedMB)
			p.Notes = append(p.Notes, fmt.Sprintf("%s has no memory limit; its service gets one of %d MB%s, which can be changed", c.Name, c.MemoryMB, uses))
		}
		s := Service{Name: name, Container: c.Name, Image: c.ImageID, Env: env(c.Env, c.Image.Env),
			MemoryMB: c.MemoryMB, CPUs: c.CPUs}
		if !slices.Equal(c.Command, c.Image.Command) {
			s.Command = slices.Clone(c.Command)
		}
		for _, n := range c.Networks {
			if n != "bridge" && n != "host" && n != "none" && !strings.HasPrefix(n, "zyphron") {
				s.Networks = append(s.Networks, n)
			}
		}
		if c.Hardened {
			p.Notes = append(p.Notes, c.Name+" has no-new-privileges, which its service will not have; adopted, it keeps it")
		}
		if len(c.Aliases) > 0 {
			p.Notes = append(p.Notes, fmt.Sprintf("%s is reached as %s by its neighbours (other containers, Prometheus, host scripts): "+
				"those names stop with the old container, so point them elsewhere before you stop it", c.Name, strings.Join(c.Aliases, ", ")))
		}
		for _, m := range c.Mounts {
			mt := mount(m)
			s.Volumes = append(s.Volumes, mt)
			if wd := strings.TrimRight(c.Labels[LabelWorkingDir], "/"); wd != "" && strings.HasPrefix(mt.Source, "/") &&
				(mt.Source == wd || strings.HasPrefix(mt.Source, wd+"/")) {
				p.Notes = append(p.Notes, fmt.Sprintf("%s mounts %s: %s is inside the Compose directory: move it out "+
					"before `zyphron import archive` (it refuses while it is mounted)", c.Name, mt.Source, mt.Source))
			}
			if !strings.HasPrefix(mt.Source, "/") && !mt.ReadOnly {
				p.Notes = append(p.Notes, fmt.Sprintf("%s writes to volume %s: the old and the new container both use it "+
					"until you stop the old one; if the app cannot, adopt it instead", c.Name, mt.Source))
			}
		}
		s.Port = port(c.Exposed, c.Ports)
		if s.Port == 0 && len(c.Exposed) == 0 {
			p.Notes = append(p.Notes, fmt.Sprintf("%s exposes no port: it becomes a worker; if it serves HTTP, "+
				"give the service %s its port afterwards", c.Name, s.Name))
		}
		if s.Port == 0 && len(c.Exposed) > 1 {
			p.Notes = append(p.Notes, fmt.Sprintf("%s exposes %v: give the service %s the one that serves HTTP afterwards", c.Name, c.Exposed, s.Name))
		}
		for _, b := range c.Ports {
			p.Notes = append(p.Notes, fmt.Sprintf("%s publishes %s on the host: the service is reached through Caddy instead; "+
				"whatever used that port must move to the route", c.Name, b))
		}
		if s.Port == 0 {
			p.Notes = append(p.Notes, c.Name+" and its service both work until you stop the old one: what must not be done twice (mails, bookings) needs it adopted instead")
		}
		copies[same] = len(p.Services)
		p.Services = append(p.Services, s)
	}
	return p
}

// imageBase is an image's last path segment without tag or digest
// ("bitnami/postgresql:16" is postgresql).
func imageBase(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		ref = ref[i+1:]
	}
	ref, _, _ = strings.Cut(ref, ":")
	return ref
}

var notLabel = regexp.MustCompile(`[^a-z0-9-]+`)
var previewName = regexp.MustCompile(`^pr-?[0-9]+(-|$)`)

// ProjectName suggests a Zyphron project for an app: a DNS label.
func ProjectName(s string) string { return serviceName(s) }

// serviceName turns a Compose service name into a Zyphron one: a DNS label
// of at most 24 characters, never one kept for previews.
func serviceName(s string) string {
	n := strings.Trim(notLabel.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if previewName.MatchString(n) {
		n = "svc-" + n
	}
	if len(n) > 24 {
		n = strings.TrimRight(n[:24], "-")
	}
	if n == "" {
		n = "svc"
	}
	return n
}

// env is the container's env without what its image sets itself.
func env(have, image []string) map[string]string {
	out := map[string]string{}
	for _, kv := range have {
		if slices.Contains(image, kv) {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func mount(s string) plan.Mount {
	m := plan.Mount{}
	parts := strings.Split(s, ":")
	if len(parts) == 3 && parts[2] == "ro" {
		m.ReadOnly = true
		parts = parts[:2]
	}
	if len(parts) == 2 {
		m.Source, m.Target = parts[0], parts[1]
	}
	return m
}

// port is the TCP port to route to: the only one exposed, or the only one of
// several that is published.
func port(exposed, published []string) int {
	var tcp []int
	for _, e := range exposed {
		n, proto, _ := strings.Cut(e, "/")
		if p, err := strconv.Atoi(n); err == nil && (proto == "" || proto == "tcp") {
			tcp = append(tcp, p)
		}
	}
	if len(tcp) == 1 {
		return tcp[0]
	}
	var pub []int
	for _, b := range published {
		_, to, _ := strings.Cut(b, "->")
		n, proto, _ := strings.Cut(to, "/")
		// Without EXPOSE any published TCP port counts; with it, only exposed ones.
		if p, err := strconv.Atoi(n); err == nil && (proto == "" || proto == "tcp") &&
			(len(tcp) == 0 || slices.Contains(tcp, p)) && !slices.Contains(pub, p) {
			pub = append(pub, p)
		}
	}
	if len(pub) == 1 {
		return pub[0]
	}
	return 0
}
