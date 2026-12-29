// Package plan defines the node plan: the desired state the server compiles and
// the agent enforces. It is the only contract between the two.
package plan

// Plan is everything one node should be running, at one revision.
type Plan struct {
	Revision   int64       `json:"revision"`
	Containers []Container `json:"containers"`
	// Services are released by the agent itself (versions, strategies, analysis).
	Services []Service `json:"services,omitempty"`
	Routes   []Route   `json:"routes"`
	Networks []string  `json:"networks,omitempty"`
	// ProjectNetworks are the projects' own networks (one for production, one
	// for previews). The agent creates them, connects Caddy to them so it can
	// reach their containers, and removes those no longer listed.
	ProjectNetworks []string `json:"project_networks,omitempty"`
	// Adopted are containers Zyphron did not create and never stops, restarts,
	// recreates or removes (design §7.17).
	Adopted []Adopted `json:"adopted,omitempty"`
	// DNS is the DNS provider connected on the server; nil when none ever was
	// (the host's own `zyphron dns set` then counts).
	DNS *DNS `json:"dns,omitempty"`
	// Monitoring turns the optional monitoring programs on; nil: off.
	Monitoring *Monitoring `json:"monitoring,omitempty"`
	// Dashboard is where Caddy serves Zyphron's server; nil: nowhere (it is
	// kept private, or runs as a service with a route of its own).
	Dashboard *Dashboard `json:"dashboard,omitempty"`
}

// Dashboard is the public address of Zyphron's server.
type Dashboard struct {
	Host string `json:"host"`
	WWW  bool   `json:"www,omitempty"` // www.<Host> leads there too
}

// Monitoring is how the monitoring programs run. The agent asks for Grafana's
// password itself (GET /v1/agent/monitoring): plans are stored and logged.
type Monitoring struct {
	Host     string `json:"host,omitempty"`      // Grafana's
	Network  string `json:"network,omitempty"`   // Caddy's, which Grafana joins
	KeepDays int    `json:"keep_days,omitempty"` // of metrics and logs
}

// MonitoringNeedsMB is the memory monitoring needs to spare before it starts.
const MonitoringNeedsMB = 700

// DNS names the revision of the server's DNS settings. The agent asks for the
// secret itself (GET /v1/agent/dns): plans are stored and logged. An empty
// Domain means the provider was disconnected.
type DNS struct {
	Domain string `json:"domain,omitempty"`
	Rev    string `json:"rev,omitempty"`
}

// Adopted is a container Zyphron manages without ever restarting it: it
// connects it to networks, sets its limits and restart policy live, routes to
// it, and reports when it drifts from what was recorded.
type Adopted struct {
	// Name is the container's name: how it is found and reached on networks.
	Name    string `json:"name"`
	Project string `json:"project"`
	// ID and the Compose labels find it again after Docker recreated it
	// outside Zyphron (then its id changed: that is drift).
	ID             string   `json:"id,omitempty"`
	ComposeProject string   `json:"compose_project,omitempty"`
	ComposeService string   `json:"compose_service,omitempty"`
	Networks       []string `json:"networks,omitempty"`
	MemoryMB       int      `json:"memory_mb,omitempty"`
	CPUs           float64  `json:"cpus,omitempty"`
	Restart        string   `json:"restart,omitempty"`
	// Spec is what was recorded when it was adopted; nil until the agent has
	// first reported it.
	Spec *AdoptedSpec `json:"spec,omitempty"`
}

// AdoptedSpec is an adopted container as it was when first seen: enough to
// create it again (design §7.17). ImageID, Env, Mounts and Ports only a
// restart could change, so a difference there is drift; the rest is a record
// (Zyphron itself changes networks and the restart policy).
type AdoptedSpec struct {
	ImageID    string   `json:"image_id"`
	Env        []string `json:"env,omitempty"`
	Mounts     []string `json:"mounts,omitempty"`
	Ports      []string `json:"ports,omitempty"`
	Image      string   `json:"image,omitempty"` // the reference it was created from
	Command    []string `json:"command,omitempty"`
	Entrypoint []string `json:"entrypoint,omitempty"`
	Networks   []string `json:"networks,omitempty"` // before Zyphron connected it
	Restart    string   `json:"restart,omitempty"`  // before Zyphron changed it
}

// Container is one container the agent keeps running.
type Container struct {
	// Service is the stable identity the agent reconciles by (unique per plan).
	Service string `json:"service"`
	// Name is the preferred container name; the agent may suffix it.
	Name string `json:"name"`
	// System marks a bootstrap component from the agent's system.yaml. Server
	// plans cannot set it (the agent clears it).
	System bool `json:"system,omitempty"`
	// Update is how a changed spec is rolled out: "" starts the new container
	// before stopping the old one (refused for containers with host ports or named
	// volumes, which cannot run twice); UpdateRecreate stops the old one first and
	// is chosen explicitly by the owner.
	Update string            `json:"update,omitempty"`
	Image  string            `json:"image"`
	Env    map[string]string `json:"env,omitempty"`
	// EnvFile is a host file of KEY=VALUE lines added to Env when the container
	// is created, so a secret stays out of the plan; only system components
	// (the agent's own overlay) may set it.
	EnvFile  string   `json:"env_file,omitempty"`
	Command  []string `json:"command,omitempty"`
	Networks []string `json:"networks,omitempty"`
	// Aliases are the container's DNS names on its networks; empty means the
	// service name (plain containers). Version containers use their own name.
	Aliases  []string     `json:"aliases,omitempty"`
	Volumes  []Mount      `json:"volumes,omitempty"`
	Ports    []Port       `json:"ports,omitempty"`
	MemoryMB int          `json:"memory_mb,omitempty"`
	CPUs     float64      `json:"cpus,omitempty"`
	Health   *HealthCheck `json:"health,omitempty"`
	// SecurityOpt are Docker security options (e.g. seccomp=unconfined for
	// rootless BuildKit); only system components may set them.
	SecurityOpt []string `json:"security_opt,omitempty"`
	// Sysctls are kernel settings of the container's own namespaces; only system
	// components may set them. The agent leaves out what this kernel lacks.
	Sysctls map[string]string `json:"sysctls,omitempty"`
	// OOMScoreAdj makes the kernel kill this container first (1000) under
	// memory pressure; the agent's ballast uses it.
	OOMScoreAdj int `json:"oom_score_adj,omitempty"`
	// Restart is a Docker restart policy: "", "no", "unless-stopped", "always" or "on-failure".
	Restart string `json:"restart,omitempty"`
}

// UpdateRecreate stops the old container before starting the new one.
const UpdateRecreate = "recreate"

// Mount binds a host path or named volume into a container.
type Mount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Port publishes a container port on the host.
type Port struct {
	HostIP    string `json:"host_ip,omitempty"`
	Host      int    `json:"host"`
	Container int    `json:"container"`
	Proto     string `json:"proto,omitempty"`
}

// HealthCheck is a Docker health check.
type HealthCheck struct {
	Cmd       []string `json:"cmd"`
	IntervalS int      `json:"interval_s,omitempty"`
	TimeoutS  int      `json:"timeout_s,omitempty"`
	Retries   int      `json:"retries,omitempty"`
}

// Route sends traffic for some hostnames to weighted upstream services.
type Route struct {
	Hosts     []string   `json:"hosts"`
	Upstreams []Upstream `json:"upstreams"`
	// HealthPath is the page the outside monitor asks for; "" means "/".
	HealthPath string `json:"health_path,omitempty"`
	// Preview marks a pull request's preview route (not watched from outside).
	Preview bool `json:"preview,omitempty"`
	// Cloudflare marks a route of a project behind Cloudflare's proxy: clients'
	// addresses then come from CF-Connecting-IP, trusted only from Cloudflare.
	Cloudflare bool `json:"cloudflare,omitempty"`
	// Internal marks Zyphron's own server's route: Caddy also serves it on the
	// agent's internal listener, so the agent follows the blue-green switch.
	Internal bool `json:"internal,omitempty"`
	// Down is set by the agent: nothing of it runs, so Caddy answers 503.
	Down bool `json:"down,omitempty"`
	// HTTP are the header rules and redirects of the route's service.
	HTTP *HTTPRules `json:"http,omitempty"`
}

// Upstream is one service behind a route and its share of traffic.
type Upstream struct {
	Service string `json:"service"`
	Port    int    `json:"port"`
	Weight  int    `json:"weight"`
}
