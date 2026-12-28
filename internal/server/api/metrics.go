package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// putMetrics stores minutes the agent recorded.
func (s *server) putMetrics(w http.ResponseWriter, r *http.Request) {
	var ps []plan.MetricPoint
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&ps); err != nil {
		writeError(w, http.StatusBadRequest, "metrics: "+err.Error())
		return
	}
	latest := time.Now().Add(5 * time.Minute)
	for _, p := range ps {
		if !plan.ValidSubject(p.Subject) || !p.At.Equal(p.At.Truncate(time.Minute)) || p.At.After(latest) || len(p.Latency) > plan.LatencyBuckets {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("metrics: a bad point for %q at %s", p.Subject, p.At))
			return
		}
	}
	if err := s.ops.PutMetrics(r.Context(), ps); err != nil {
		s.fail(w, "metrics", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// MetricReply is one subject's history.
type MetricReply struct {
	Of     string        `json:"of"`
	From   time.Time     `json:"from"`
	To     time.Time     `json:"to"`
	StepS  int           `json:"step_s"`
	Points []MetricValue `json:"points"` // steps without a reading are missing
}

// MetricValue is a point with its percentiles worked out.
type MetricValue struct {
	plan.MetricPoint
	Latency []int   `json:"latency,omitempty"` // left out: P50 and P95 say it
	P50     float64 `json:"p50_ms,omitempty"`
	P95     float64 `json:"p95_ms,omitempty"`
}

// ValueOf works out p's percentiles.
func ValueOf(p plan.MetricPoint) MetricValue {
	ms := func(q float64) float64 {
		return float64(plan.Percentile(p.Latency, q).Round(100*time.Microsecond)) / float64(time.Millisecond)
	}
	return MetricValue{MetricPoint: p, P50: ms(0.5), P95: ms(0.95)}
}

// MetricSubject turns host, project/service or container:name into a subject.
func MetricSubject(of string) (string, error) {
	if of == "" || of == plan.SubjectHost {
		return plan.SubjectHost, nil
	}
	if name, ok := strings.CutPrefix(of, "container:"); ok && plan.ValidSubject(plan.ContainerSubject(name)) {
		return plan.ContainerSubject(name), nil
	}
	if p, svc, ok := strings.Cut(of, "/"); ok && p != "" && svc != "" && plan.ValidSubject(plan.ServiceSubject(p+"-"+svc)) {
		return plan.ServiceSubject(p + "-" + svc), nil
	}
	return "", errors.New("of must be host, <project>/<service> or container:<name>")
}

// MetricStep picks the step for a span so that a chart has at most some 200
// points, and never one finer than what is kept.
func MetricStep(span time.Duration) time.Duration {
	for _, s := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, 6 * time.Hour} {
		if span/s <= 200 && (s >= time.Hour || span <= db.KeepMinutes) {
			return s
		}
	}
	return 24 * time.Hour
}

func (s *server) metrics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	subject, err := MetricSubject(q.Get("of"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	span := 24 * time.Hour
	if v := q.Get("last"); v != "" {
		if span, err = ParseSpan(v); err != nil {
			writeError(w, http.StatusBadRequest, "last: "+err.Error())
			return
		}
	}
	to, step := time.Now().UTC(), MetricStep(span)
	ps, err := s.ops.Metrics(r.Context(), subject, to.Add(-span), to, step)
	if err != nil {
		s.fail(w, "metrics", err)
		return
	}
	out := MetricReply{Of: q.Get("of"), From: to.Add(-span).Truncate(step), To: to, StepS: int(step.Seconds()), Points: []MetricValue{}}
	if out.Of == "" {
		out.Of = plan.SubjectHost
	}
	for _, p := range ps {
		out.Points = append(out.Points, ValueOf(p))
	}
	writeJSON(w, http.StatusOK, out)
}

// ParseSpan reads a duration that may be in days: 90m, 24h, 7d.
func ParseSpan(v string) (time.Duration, error) {
	var d time.Duration
	var err error
	if n, ok := strings.CutSuffix(v, "d"); ok {
		d, err = time.ParseDuration(n + "h")
		d *= 24
	} else {
		d, err = time.ParseDuration(v)
	}
	if err != nil || d < 10*time.Minute || d > db.KeepHours {
		return 0, fmt.Errorf("%q: want something like 90m, 24h or 7d, from 10 minutes to a year", v)
	}
	return d, nil
}

// usage is what everything uses now: each subject's last minute.
func (s *server) usage(w http.ResponseWriter, r *http.Request) {
	ps, err := s.ops.LatestMetrics(r.Context(), time.Now(), AgentLateAfter+time.Minute)
	if err != nil {
		s.fail(w, "usage", err)
		return
	}
	out := []MetricValue{}
	for _, p := range ps {
		out = append(out, ValueOf(p))
	}
	writeJSON(w, http.StatusOK, out)
}
