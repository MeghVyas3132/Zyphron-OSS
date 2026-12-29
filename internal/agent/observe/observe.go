// Package observe runs the optional monitoring programs: OpenTelemetry's
// collector, VictoriaMetrics, VictoriaLogs, Jaeger and Grafana. Apps come first:
// they are started only with room to spare, stopped when memory gets short, and
// never needed for anything Zyphron itself does.
package observe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Network joins the parts to each other. Of them only the collector is on the
// projects' networks, and only Grafana on Caddy's.
const Network = "zyphron-monitoring"

// Services of the parts.
const (
	Collector = "zyphron-otel"
	Metrics   = "zyphron-metrics"
	Logs      = "zyphron-logs"
	Traces    = "zyphron-traces"
	Grafana   = "zyphron-grafana"
)

// GrafanaPort is where Caddy reaches Grafana.
const GrafanaPort = 3000

// Where the agent itself reaches the stores, on the loopback only.
const (
	metricsPort = 17801
	logsPort    = 17802
	grafanaPort = 17803
)

// Feed kinds.
const (
	KindOn     = "monitoring.on"
	KindPaused = "monitoring.paused"
)

const (
	// needs is the memory the parts use together, with some to grow.
	needs = plan.MonitoringNeedsMB << 20
	// low is the share of memory that must stay available while they run.
	lowPercent = 12
	lowFor     = 2 * time.Minute
	roomFor    = 30 * time.Minute
	retryAfter = 5 * time.Minute
)

//go:embed files
var files embed.FS

// Monitor keeps the parts as the plan wants them. Its methods are called from
// the agent's loop and return at once; downloads happen beside it.
type Monitor struct {
	Dir      string // its configuration and secret, readable by root only
	RT       runtime.Runtime
	Password func(context.Context) (string, error) // Grafana's, from the server
	Memory   func() (total, available uint64, err error)
	Log      *slog.Logger
	Now      func() time.Time // default time.Now

	st     *saved
	lowAt  time.Time // memory has been short since
	roomAt time.Time // and there has been room since
	disk   bool      // the disk is filling up
	want   *plan.Monitoring

	running atomic.Bool // for the shippers, which run beside the loop

	mu      sync.Mutex
	busy    bool
	ready   string // what was prepared
	parts   []plan.Container
	err     error
	retryAt time.Time
}

type saved struct {
	Running bool      `json:"running"`
	Paused  time.Time `json:"paused,omitzero"`
}

func (m *Monitor) load() {
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.st != nil {
		return
	}
	m.st = &saved{}
	if b, err := os.ReadFile(filepath.Join(m.Dir, "state.json")); err == nil {
		_ = json.Unmarshal(b, m.st)
	}
	m.running.Store(m.st.Running)
}

func (m *Monitor) save(st saved) {
	if *m.st == st {
		return
	}
	*m.st = st
	m.running.Store(st.Running)
	b, _ := json.Marshal(st)
	if err := errors.Join(os.MkdirAll(m.Dir, 0o700), os.WriteFile(filepath.Join(m.Dir, "state.json"), b, 0o600)); err != nil {
		m.Log.Error("keep the state of the monitoring", "err", err)
	}
}

// Sync takes what the plan wants (nil: off) and says what the agent's pass is to
// run. keep names parts that must stay as they are for now, while their next
// version is downloaded.
func (m *Monitor) Sync(ctx context.Context, want *plan.Monitoring, diskFilling bool) (run []plan.Container, keep []string, evs []release.Event) {
	m.load()
	m.want, m.disk = want, diskFilling
	if want == nil {
		m.save(saved{})
		m.mu.Lock()
		m.ready, m.parts, m.err, m.retryAt = "", nil, nil, time.Time{}
		m.mu.Unlock()
		m.lowAt, m.roomAt = time.Time{}, time.Time{}
		return nil, nil, nil
	}
	now := m.Now()
	short, room := m.memory()
	if m.st.Running {
		if !short {
			m.lowAt = time.Time{}
		} else if m.lowAt.IsZero() {
			m.lowAt = now
		}
		if diskFilling || short && now.Sub(m.lowAt) >= lowFor {
			m.save(saved{Paused: now})
			m.lowAt, m.roomAt = time.Time{}, time.Time{}
			why := "memory is short"
			if diskFilling {
				why = "the disk is filling up"
			}
			evs = append(evs, event(KindPaused, now, "monitoring is paused because "+why+": apps come first. It starts again by itself when there has been room for half an hour; what it kept is still there"))
			return nil, nil, evs
		}
	} else {
		if !room || diskFilling {
			m.roomAt = time.Time{}
			return nil, nil, nil
		}
		if m.roomAt.IsZero() {
			m.roomAt = now
		}
		if !m.st.Paused.IsZero() && now.Sub(m.roomAt) < roomFor {
			return nil, nil, nil
		}
	}

	id := fingerprint(*want)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ready != id {
		if !m.busy && !now.Before(m.retryAt) {
			m.busy = true
			go m.prepare(ctx, *want, id)
		}
		if m.st.Running {
			return m.parts, Services(), nil
		}
		return nil, nil, nil
	}
	if !m.st.Running {
		m.save(saved{Running: true})
		evs = append(evs, event(KindOn, now, "monitoring is running: metrics, logs, traces and Grafana"))
	}
	return m.parts, nil, evs
}

func event(kind string, at time.Time, msg string) release.Event {
	return release.Event{ID: fmt.Sprintf("%s-%d", kind, at.UnixNano()), Service: "host", Kind: kind, Message: msg, At: at.UTC()}
}

// memory tells whether it is short, and whether there is room to start in.
func (m *Monitor) memory() (short, room bool) {
	total, available, err := m.Memory()
	if err != nil || total == 0 {
		return false, false // unknown: nothing starts, nothing stops
	}
	floor := total / 100 * lowPercent
	return available < floor, available >= floor+needs
}

// Services are the parts' names.
func Services() []string { return []string{Metrics, Logs, Traces, Collector, Grafana} }

// Images are what the parts run, for the cleaner to leave alone.
func Images() []plan.Container { return parts(plan.Monitoring{}, "", "") }

// Running reports whether the stores can be sent to.
func (m *Monitor) Running() bool {
	return m.running.Load()
}

// Status is for the dashboard; nil when it is off.
func (m *Monitor) Status() *plan.MonitoringStatus {
	if m.want == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.st.Running && m.err != nil:
		return &plan.MonitoringStatus{State: "on", Why: "its next version could not be prepared: " + m.err.Error()}
	case m.st.Running:
		return &plan.MonitoringStatus{State: "on"}
	case m.err != nil:
		return &plan.MonitoringStatus{State: "failed", Why: m.err.Error()}
	case m.disk:
		return &plan.MonitoringStatus{State: "paused", Why: "less than 20 % of the disk is free: apps need the rest"}
	case !m.st.Paused.IsZero():
		return &plan.MonitoringStatus{State: "paused", Why: "apps need the memory or the disk"}
	case m.roomAt.IsZero():
		return &plan.MonitoringStatus{State: "paused", Why: fmt.Sprintf("it needs %d MB more than the server has to spare", plan.MonitoringNeedsMB)}
	}
	return &plan.MonitoringStatus{State: "starting", Why: "downloading the programs"}
}

// prepare writes the configuration and downloads the images.
func (m *Monitor) prepare(ctx context.Context, want plan.Monitoring, id string) {
	list, err := m.make(ctx, want, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.busy = false
	if m.err = err; err != nil {
		m.retryAt = m.Now().Add(retryAfter)
		m.Log.Error("prepare the monitoring", "err", err)
		return
	}
	m.ready, m.parts, m.retryAt = id, list, time.Time{}
}

func (m *Monitor) make(ctx context.Context, want plan.Monitoring, id string) ([]plan.Container, error) {
	pw, err := m.Password(ctx)
	if err != nil {
		return nil, fmt.Errorf("ask the server for Grafana's password: %w", err)
	}
	conf := filepath.Join(m.Dir, id)
	if err := unpack(conf); err != nil {
		return nil, err
	}
	// Readable by Grafana's own user in its container; the directory above
	// keeps everyone else on the host out.
	secret := filepath.Join(m.Dir, "grafana-password")
	if err := share(secret, []byte(pw)); err != nil {
		return nil, err
	}
	list := parts(want, conf, secret)
	for _, c := range list {
		if have, err := m.RT.HasImage(ctx, c.Image); err == nil && have {
			continue
		}
		pull, cancel := context.WithTimeout(ctx, 30*time.Minute)
		err := m.RT.Pull(pull, c.Image)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", c.Image, err)
		}
	}
	return list, nil
}

func unpack(dir string) error {
	return fs.WalkDir(files, "files", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		to := filepath.Join(dir, strings.TrimPrefix(p, "files"))
		if d.IsDir() {
			return errors.Join(os.MkdirAll(to, 0o700), os.Chmod(to, 0o755)) //nolint:gosec // read by the containers' own users; the directory above is root's
		}
		b, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		return share(to, b)
	})
}

// share writes a file the containers' own users can read. One that is right is
// left alone: a container may have it mounted.
func share(path string, b []byte) error {
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, b) {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return errors.Join(os.WriteFile(path, b, 0o600), os.Chmod(path, 0o444)) //nolint:gosec // the directory above is root's
}

// fingerprint changes with anything the parts are made from.
func fingerprint(want plan.Monitoring) string {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode(parts(want, "", ""))
	_ = fs.WalkDir(files, "files", func(p string, d fs.DirEntry, _ error) error {
		if !d.IsDir() {
			b, _ := files.ReadFile(p)
			_, _ = fmt.Fprintf(h, "%s %d ", p, len(b))
			_, _ = h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func parts(want plan.Monitoring, conf, secret string) []plan.Container {
	days := want.KeepDays
	if days == 0 {
		days = 14
	}
	at := func(p string) string { return filepath.Join(conf, p) }
	grafana := map[string]string{ //nolint:gosec // a path, no password
		"GF_SECURITY_ADMIN_USER":                    "admin",
		"GF_SECURITY_ADMIN_PASSWORD__FILE":          "/run/secrets/grafana-password",
		"GF_SECURITY_DISABLE_GRAVATAR":              "true",
		"GF_USERS_ALLOW_SIGN_UP":                    "false",
		"GF_ANALYTICS_REPORTING_ENABLED":            "false",
		"GF_ANALYTICS_CHECK_FOR_UPDATES":            "false",
		"GF_SNAPSHOTS_EXTERNAL_ENABLED":             "false",
		"GF_LOG_LEVEL":                              "warn",
		"GF_PLUGINS_PREINSTALL":                     "victoriametrics-logs-datasource@0.36.1",
		"GF_PLUGINS_PREINSTALL_AUTO_UPDATE":         "false",
		"GF_DASHBOARDS_DEFAULT_HOME_DASHBOARD_PATH": "/etc/grafana/provisioning/dashboards/server.json",
		"GOMEMLIMIT":                                "320MiB",
	}
	if want.Host != "" {
		grafana["GF_SERVER_ROOT_URL"] = "https://" + want.Host + "/"
		grafana["GF_SECURITY_COOKIE_SECURE"] = "true"
	}
	nets := []string{Network}
	if want.Network != "" {
		nets = append(nets, want.Network)
	}
	list := []plan.Container{
		{Service: Metrics, Image: "victoriametrics/victoria-metrics:v1.159.0", MemoryMB: 256,
			Command: []string{"-storageDataPath=/data", fmt.Sprintf("-retentionPeriod=%dd", days), "-storage.minFreeDiskSpaceBytes=2GB"},
			Volumes: []plan.Mount{{Source: Metrics, Target: "/data"}},
			Ports:   []plan.Port{{HostIP: "127.0.0.1", Host: metricsPort, Container: 8428}}},
		{Service: Logs, Image: "victoriametrics/victoria-logs:v1.57.0", MemoryMB: 256,
			Command: []string{"-storageDataPath=/data", fmt.Sprintf("-retentionPeriod=%dd", days), "-retention.maxDiskSpaceUsageBytes=3GB", "-storage.minFreeDiskSpaceBytes=2GB"},
			Volumes: []plan.Mount{{Source: Logs, Target: "/data"}},
			Ports:   []plan.Port{{HostIP: "127.0.0.1", Host: logsPort, Container: 9428}}},
		{Service: Traces, Image: "jaegertracing/jaeger:2.23.0", MemoryMB: 256, Env: map[string]string{"GOMEMLIMIT": "200MiB"},
			Command: []string{"--config", "/etc/jaeger.yaml"},
			Volumes: []plan.Mount{{Source: Traces, Target: "/tmp"}, {Source: at("jaeger.yaml"), Target: "/etc/jaeger.yaml", ReadOnly: true}}},
		{Service: Collector, Image: "otel/opentelemetry-collector:0.167.0", MemoryMB: 128, Env: map[string]string{"GOMEMLIMIT": "100MiB"},
			Command: []string{"--config", "/etc/collector.yaml"},
			Volumes: []plan.Mount{{Source: at("collector.yaml"), Target: "/etc/collector.yaml", ReadOnly: true}}},
		{Service: Grafana, Image: "grafana/grafana:13.4.1", MemoryMB: 448, Env: grafana, Networks: nets,
			Volumes: []plan.Mount{{Source: Grafana, Target: "/var/lib/grafana"},
				{Source: at("grafana/datasources"), Target: "/etc/grafana/provisioning/datasources", ReadOnly: true},
				{Source: at("grafana/dashboards"), Target: "/etc/grafana/provisioning/dashboards", ReadOnly: true},
				{Source: secret, Target: "/run/secrets/grafana-password", ReadOnly: true}},
			Ports: []plan.Port{{HostIP: "127.0.0.1", Host: grafanaPort, Container: GrafanaPort}}},
	}
	for i := range list {
		c := &list[i]
		c.Name, c.Update, c.Restart = c.Service, plan.UpdateRecreate, "unless-stopped"
		c.CPUs = 1
		c.OOMScoreAdj = 800 // killed before any app
		if c.Networks == nil {
			c.Networks = []string{Network}
		}
	}
	return list
}
