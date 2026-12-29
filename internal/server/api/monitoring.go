package api

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/sealed"
)

// Monitoring is the owner's switch for the monitoring programs.
type Monitoring struct {
	On       bool   `json:"on"`
	KeepDays int    `json:"keep_days"`
	Password string `json:"password"` // Grafana's; it takes it when it first starts, so it stays
}

// MonitoringStore keeps it, sealed.
type MonitoringStore = sealed.Value[Monitoring]

// NewMonitoringStore keeps the switch in secrets; without a box it stays off.
func NewMonitoringStore(secrets sealed.Secrets, box sealed.Box) *MonitoringStore {
	return &MonitoringStore{Name: "monitoring", Secrets: secrets, Box: box}
}

const (
	grafanaLabel   = "grafana"
	monitoringDisk = 6 << 30 // the images take 2.5 GB, and what is kept grows
	otlpEndpoint   = "http://zyphron-otel:4318"
)

// monitoringPlan is the plan's part; nil when it is off.
func (pb *publisher) monitoringPlan(ctx context.Context) (*plan.Monitoring, error) {
	if pb.monitoring == nil {
		return nil, nil
	}
	m, err := pb.monitoring.Get(ctx)
	if err != nil || m == nil || !m.On {
		return nil, err
	}
	return &plan.Monitoring{Host: pb.base.Host(grafanaLabel), Network: pb.base.Network, KeepDays: m.KeepDays}, nil
}

// tellApps gives every app the address for its telemetry, as OpenTelemetry's
// libraries read it. Running copies keep the environment they started with.
func tellApps(services []plan.Service) {
	for _, s := range services {
		if s.SelfDeploy {
			continue
		}
		for _, v := range []*plan.Version{s.Stable, s.Candidate} {
			if v == nil {
				continue
			}
			if v.Container.Env == nil {
				v.Container.Env = map[string]string{}
			}
			env := v.Container.Env
			if _, own := env["OTEL_EXPORTER_OTLP_ENDPOINT"]; own {
				continue
			}
			env["OTEL_EXPORTER_OTLP_ENDPOINT"] = otlpEndpoint
			for k, val := range map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf", "OTEL_SERVICE_NAME": s.ID()} {
				if _, own := env[k]; !own {
					env[k] = val
				}
			}
		}
	}
}

func (s *server) mountMonitoring(mux *http.ServeMux, st *MonitoringStore) {
	s.pub.monitoring = st
	get := func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.Context())
		if err != nil {
			s.fail(w, "read the monitoring's switch", err)
			return
		}
		out := map[string]any{"on": m != nil && m.On, "needs_mb": plan.MonitoringNeedsMB}
		if m != nil {
			out["keep_days"] = m.KeepDays
		}
		if m != nil && m.On {
			out["url"], out["state"] = "https://"+s.pub.base.Host(grafanaLabel), "starting"
			if a, err := s.ops.AgentStatus(r.Context()); err == nil && a.Monitoring != nil {
				out["state"], out["why"] = a.Monitoring.State, a.Monitoring.Why
			}
		}
		writeJSON(w, http.StatusOK, out)
	}
	mux.Handle("GET /v1/monitoring", s.auth("owner", get))
	mux.Handle("PUT /v1/monitoring", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			On       bool `json:"on"`
			KeepDays int  `json:"keep_days"`
		}
		if !decode(w, r, &q) {
			return
		}
		if q.KeepDays < 0 || q.KeepDays > 90 {
			writeError(w, http.StatusUnprocessableEntity, "metrics and logs are kept for 1 to 90 days")
			return
		}
		s.pub.mu.Lock()
		defer s.pub.mu.Unlock()
		was, err := st.Get(r.Context())
		if err != nil {
			s.fail(w, "read the monitoring's switch", err)
			return
		}
		next := Monitoring{On: q.On, KeepDays: q.KeepDays}
		if was != nil {
			next.Password = was.Password
			next.KeepDays = cmp.Or(q.KeepDays, was.KeepDays) // not said: as it was, and nothing older is deleted
		}
		next.KeepDays = cmp.Or(next.KeepDays, 14)
		if next.Password == "" {
			next.Password = rand.Text()
		}
		if q.On && (was == nil || !was.On) {
			if why, err := s.noRoom(r.Context()); err != nil {
				s.fail(w, "read the server's room", err)
				return
			} else if why != "" {
				writeError(w, http.StatusConflict, why)
				return
			}
			snap, err := s.model.Snapshot(r.Context())
			if err != nil {
				s.fail(w, "snapshot", err)
				return
			}
			if err := s.free(r.Context(), snap, grafanaLabel, "", false); err != nil {
				s.refuseAddress(w, err)
				return
			}
		}
		if err := st.Put(r.Context(), &next); err != nil {
			s.fail(w, "store the monitoring's switch", err)
			return
		}
		if _, err := s.pub.publish(r.Context(), nil); err != nil {
			s.fail(w, "publish", fmt.Errorf("monitoring switched, plan not published: %w", err))
			return
		}
		s.audit(r, "monitoring.set", map[string]any{"on": next.On, "keep_days": next.KeepDays})
		get(w, r)
	}))
	mux.Handle("GET /v1/monitoring/password", s.auth("owner", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.Context())
		if err != nil {
			s.fail(w, "read the monitoring's switch", err)
			return
		}
		if m == nil || m.Password == "" {
			writeError(w, http.StatusNotFound, "monitoring was never on, so Grafana has no password yet")
			return
		}
		s.audit(r, "monitoring.password", nil)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"user": "admin", "password": m.Password})
	}))
	mux.Handle("GET /v1/agent/monitoring", s.auth("agent", func(w http.ResponseWriter, r *http.Request) {
		m, err := st.Get(r.Context())
		if err != nil {
			s.fail(w, "read the monitoring's switch", err)
			return
		}
		pw := ""
		if m != nil && m.On {
			pw = m.Password
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"password": pw})
	}))
}

// noRoom says why monitoring would not fit beside the apps.
func (s *server) noRoom(ctx context.Context) (string, error) {
	st, err := s.ops.AgentStatus(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if err != nil || st.Host == nil || time.Since(st.ObservedAt) > AgentLateAfter {
		return "the agent has not said lately how much room the server has; try again in a minute", nil
	}
	if spare := int64(st.Host.MemoryAvailable) - int64(st.Host.MemoryTotal/100*12); spare < plan.MonitoringNeedsMB<<20 { //nolint:gosec // memory sizes
		return fmt.Sprintf("monitoring needs %d MB of memory to spare, and beside your apps there are %d MB", plan.MonitoringNeedsMB, max(spare>>20, 0)), nil
	}
	if i := slices.IndexFunc(st.Host.Disks, func(d plan.DiskReading) bool { return d.Free < monitoringDisk }); i >= 0 {
		return fmt.Sprintf("monitoring needs 6 GB of free disk, and %s has %d GB", st.Host.Disks[i].Path, st.Host.Disks[i].Free>>30), nil
	}
	return "", nil
}

// monitoringHost is Grafana's address while it is on, which no app may take.
func (s *server) monitoringHost(ctx context.Context) string {
	m, err := s.pub.monitoringPlan(ctx)
	if err != nil || m == nil {
		return ""
	}
	return m.Host
}
