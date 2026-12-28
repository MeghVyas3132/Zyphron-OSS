package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/ops"
)

// OpsStore reads what the status, incidents and report are made of (db.DB
// satisfies it).
type OpsStore interface {
	OpenProblems(ctx context.Context) ([]compile.StoredEvent, error)
	IncidentEvents(ctx context.Context, since time.Time) ([]compile.StoredEvent, error)
	AgentStatus(ctx context.Context) (plan.Status, error)
	AgentLastSeen(ctx context.Context) (at time.Time, ever bool, err error)
	WatchHeartbeat(ctx context.Context) ([]byte, time.Time, error)
	PutMetrics(ctx context.Context, ps []plan.MetricPoint) error
	Metrics(ctx context.Context, subject string, from, to time.Time, step time.Duration) ([]plan.MetricPoint, error)
	LatestMetrics(ctx context.Context, now time.Time, age time.Duration) ([]plan.MetricPoint, error)
}

// AgentLateAfter is how long an agent may be quiet before it counts as gone.
const AgentLateAfter = 3 * time.Minute

type statusService struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	State   string `json:"state"` // live, releasing, problem or empty (nothing deployed)
	Release string `json:"release,omitempty"`
	Image   string `json:"image,omitempty"`
}

type statusReply struct {
	OK          bool                  `json:"ok"` // nothing needs the owner
	AgentSeen   *time.Time            `json:"agent_seen,omitempty"`
	AgentLate   bool                  `json:"agent_late"`
	AgentErrors map[string]string     `json:"agent_errors,omitempty"`
	Host        *plan.HostReading     `json:"host,omitempty"`
	WatchSeen   *time.Time            `json:"watch_seen,omitempty"`
	SitesDown   []string              `json:"sites_down"`
	Services    []statusService       `json:"services"`
	Problems    []compile.StoredEvent `json:"problems"`
}

// status is the whole install at a glance.
func (s *server) status(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		s.fail(w, "snapshot", err)
		return
	}
	out := statusReply{SitesDown: []string{}, Services: []statusService{}}
	if out.Problems, err = s.ops.OpenProblems(ctx); err != nil {
		s.fail(w, "open problems", err)
		return
	}
	at, ever, err := s.ops.AgentLastSeen(ctx)
	if err != nil {
		s.fail(w, "agent", err)
		return
	}
	if out.AgentLate = !ever || time.Since(at) > AgentLateAfter; ever {
		out.AgentSeen = &at
		st, err := s.ops.AgentStatus(ctx)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			s.fail(w, "agent status", err)
			return
		}
		out.Host, out.AgentErrors = st.Host, st.Errors
	}
	body, seen, err := s.ops.WatchHeartbeat(ctx)
	if err != nil {
		s.fail(w, "watcher", err)
		return
	}
	if body != nil {
		out.WatchSeen = &seen
		var hb watchHeartbeat
		if err := json.Unmarshal(body, &hb); err != nil {
			s.log.Error("watch heartbeat", "err", err)
		}
		for _, p := range hb.Probes {
			if !p.OK {
				out.SitesDown = append(out.SitesDown, p.URL)
			}
		}
	}
	for _, p := range snap.Projects {
		for _, x := range p.Services {
			ss := statusService{Project: p.Name, Name: x.Name, State: "empty"}
			if x.Stable != nil {
				ss.State, ss.Release, ss.Image = "live", x.Stable.ID, x.Stable.Image
			}
			if x.Candidate != nil {
				ss.State = "releasing"
			}
			if slices.ContainsFunc(out.Problems, func(e compile.StoredEvent) bool { return e.Service == p.Name+"-"+x.Name }) {
				ss.State = "problem"
			}
			out.Services = append(out.Services, ss)
		}
	}
	out.Problems = append([]compile.StoredEvent{}, out.Problems...)
	out.OK = len(out.Problems) == 0 && len(out.SitesDown) == 0 && len(out.AgentErrors) == 0 && !out.AgentLate
	writeJSON(w, http.StatusOK, out)
}

// days reads ?days=, 1 to 90.
func days(r *http.Request, def int) (int, error) {
	v := r.URL.Query().Get("days")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 90 {
		return 0, fmt.Errorf("%w: days must be 1 to 90", compile.ErrInvalid)
	}
	return n, nil
}

// historyFor reads far enough back that incidents open when a period began
// are known: everything kept.
const historyFor = 90 * 24 * time.Hour

func (s *server) incidents(w http.ResponseWriter, r *http.Request) {
	n, err := days(r, 30)
	if err != nil {
		s.fail(w, "incidents", err)
		return
	}
	evs, err := s.ops.IncidentEvents(r.Context(), time.Now().Add(-historyFor))
	if err != nil {
		s.fail(w, "incidents", err)
		return
	}
	since := time.Now().AddDate(0, 0, -n)
	writeJSON(w, http.StatusOK, slices.DeleteFunc(ops.Incidents(evs), func(i ops.Incident) bool {
		return i.EndedAt != nil && i.EndedAt.Before(since)
	}))
}

// Report builds the report on a period.
func Report(ctx context.Context, st OpsStore, from, to time.Time) (ops.Report, error) {
	evs, err := st.IncidentEvents(ctx, to.Add(-historyFor))
	if err != nil {
		return ops.Report{}, err
	}
	status, err := st.AgentStatus(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return ops.Report{}, err
	}
	return ops.Build(evs, status.Host, from, to), nil
}

func (s *server) report(w http.ResponseWriter, r *http.Request) {
	n, err := days(r, 7)
	if err != nil {
		s.fail(w, "report", err)
		return
	}
	now := time.Now()
	rep, err := Report(r.Context(), s.ops, now.AddDate(0, 0, -n), now)
	if err != nil {
		s.fail(w, "report", err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ops.Report
		Text string `json:"text"`
	}{rep, rep.Text()})
}
