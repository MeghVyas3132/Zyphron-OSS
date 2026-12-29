package observe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

var hc = &http.Client{Timeout: 20 * time.Second}

func post(ctx context.Context, url, kind string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", kind)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))
	}
	return nil
}

// MetricsURL is VictoriaMetrics' import address as the agent reaches it.
var MetricsURL = fmt.Sprintf("http://127.0.0.1:%d/api/v1/import/prometheus", metricsPort)

// LogsURL is VictoriaLogs'.
var LogsURL = fmt.Sprintf("http://127.0.0.1:%d/insert/jsonline?_stream_fields=service,container&_time_field=_time&_msg_field=_msg", logsPort)

// SendMetrics copies the agent's own minutes into VictoriaMetrics. What does
// not arrive is not sent again: the server keeps the same minutes.
func SendMetrics(ctx context.Context, url string, ps []plan.MetricPoint) error {
	return post(ctx, url, "text/plain", render(ps))
}

func render(ps []plan.MetricPoint) []byte {
	var b bytes.Buffer
	for _, p := range ps {
		kind, name := "host", "host"
		if id, ok := strings.CutPrefix(p.Subject, plan.ServiceSubject("")); ok {
			kind, name = "service", id
		} else if id, ok := strings.CutPrefix(p.Subject, plan.ContainerSubject("")); ok {
			kind, name = "container", id
		}
		labels := fmt.Sprintf(`kind=%q,name=%q`, kind, name)
		put := func(metric, more string, v float64) {
			fmt.Fprintf(&b, "zyphron_%s{%s%s} %s %d\n", metric, labels, more, strconv.FormatFloat(v, 'g', -1, 64), p.At.UnixMilli())
		}
		put("cpu_cores", "", p.CPU)
		put("cpu_cores_max", "", p.CPUMax)
		put("memory_bytes", "", float64(p.Mem))
		put("memory_max_bytes", "", float64(p.MemMax))
		if p.MemLimit > 0 {
			put("memory_limit_bytes", "", float64(p.MemLimit))
		}
		put("network_receive_bytes", "", float64(p.NetRx))
		put("network_transmit_bytes", "", float64(p.NetTx))
		put("disk_read_bytes", "", float64(p.DiskRead))
		put("disk_write_bytes", "", float64(p.DiskWrite))
		if kind == "host" {
			put("disk_used_bytes", "", float64(p.DiskUsed))
			put("disk_total_bytes", "", float64(p.DiskTotal))
			put("cpu_pressure_ratio", "", p.Pressure/100)
			continue
		}
		put("copies", "", float64(p.Copies))
		put("restarts", "", float64(p.Restarts))
		put("oom_kills", "", float64(p.OOM))
		if kind == "service" {
			put("requests", "", float64(p.Requests))
			put("request_errors", "", float64(p.Errors))
			if p.Requests > 0 {
				for _, q := range []float64{0.5, 0.95, 0.99} {
					put("latency_seconds", fmt.Sprintf(`,quantile="p%g"`, q*100), plan.Percentile(p.Latency, q).Seconds())
				}
			}
		}
	}
	return b.Bytes()
}

// Follower streams a container's output as it is written (runtime.Docker).
type Follower interface {
	Follow(ctx context.Context, id string, since time.Time, line func(at time.Time, stderr bool, text []byte)) error
}

// Shipper sends what containers write to VictoriaLogs. While that is away it
// stops reading, so nothing piles up here: Docker keeps the lines.
type Shipper struct {
	RT   Follower
	List func(context.Context) ([]runtime.Observed, error)
	On   func() bool // whether to ship now
	URL  string
	Path string // how far each container was sent, kept over restarts
	Log  *slog.Logger
	Tick time.Duration // default 5 s

	mu   sync.Mutex
	sent map[string]time.Time // by container id
	read map[string]time.Time // the same, but perhaps not sent yet
}

type entry struct {
	id   string
	at   time.Time
	line []byte
}

// Run ships until ctx ends.
func (s *Shipper) Run(ctx context.Context) {
	if s.Tick == 0 {
		s.Tick = 5 * time.Second
	}
	s.sent = map[string]time.Time{}
	if b, err := os.ReadFile(s.Path); err == nil {
		_ = json.Unmarshal(b, &s.sent)
	}
	t := time.NewTicker(s.Tick)
	defer t.Stop()
	for {
		if s.On() {
			s.session(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// session follows every container until monitoring is off or ctx ends.
func (s *Shipper) session(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	lines := make(chan entry, 256)
	wg.Go(func() { s.send(ctx, lines) })
	s.mu.Lock()
	s.read = map[string]time.Time{}
	s.mu.Unlock()
	var mu sync.Mutex
	following := map[string]bool{}
	ended := map[string]bool{} // stopped containers that were read to their end
	t := time.NewTicker(s.Tick)
	defer t.Stop()
	for s.On() {
		obs, err := s.List(ctx)
		if err == nil {
			s.forget(obs)
		}
		for _, o := range obs {
			mu.Lock()
			// One that crashes at once is between two starts at every look.
			skip := following[o.ID] || o.State == "created" || ended[o.ID] && !o.Running && o.State != "restarting" || slices.Contains(Services(), o.Labels[runtime.LabelService]) || private(o)
			if !skip {
				following[o.ID], ended[o.ID] = true, !o.Running
			}
			mu.Unlock()
			if skip {
				continue
			}
			wg.Go(func() {
				if err := s.follow(ctx, o, lines); err != nil && ctx.Err() == nil {
					s.Log.Debug("follow logs", "container", o.Name, "err", err)
				}
				mu.Lock()
				delete(following, o.ID)
				mu.Unlock()
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// private: a job of Zyphron's own, a restore for one, whose output is a whole
// database. What an app's cron jobs and release commands write is its log.
func private(o runtime.Observed) bool {
	return o.Labels[runtime.LabelJob] != "" && o.Labels[runtime.LabelCron] == "" && o.Labels[runtime.LabelCommand] == ""
}

func (s *Shipper) follow(ctx context.Context, o runtime.Observed, lines chan<- entry) error {
	s.mu.Lock()
	since, known := s.sent[o.ID]
	if at, ok := s.read[o.ID]; ok && at.After(since) {
		since, known = at, true
	}
	s.mu.Unlock()
	if !known {
		since = time.Now().Add(-time.Hour)
	}
	service := o.Labels[runtime.LabelService]
	if service == "" {
		service = o.Name
	}
	return s.RT.Follow(ctx, o.ID, since, func(at time.Time, stderr bool, text []byte) {
		if known && !at.After(since) {
			return // Docker's "since" includes the line that was sent last
		}
		stream := "stdout"
		if stderr {
			stream = "stderr"
		}
		b, err := json.Marshal(map[string]string{"_time": at.UTC().Format(time.RFC3339Nano), "_msg": strings.ToValidUTF8(string(text), "?"),
			"service": service, "container": o.Name, "stream": stream})
		if err != nil {
			return
		}
		select {
		case lines <- entry{o.ID, at, b}:
			s.mu.Lock()
			if at.After(s.read[o.ID]) {
				s.read[o.ID] = at
			}
			s.mu.Unlock()
		case <-ctx.Done():
		}
	})
}

// send posts lines in batches, and again until they are taken.
func (s *Shipper) send(ctx context.Context, lines <-chan entry) {
	const most = 512 << 10
	var body bytes.Buffer
	upTo := map[string]time.Time{}
	add := func(e entry) {
		body.Write(e.line)
		body.WriteByte('\n')
		if e.at.After(upTo[e.id]) {
			upTo[e.id] = e.at
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case e := <-lines:
			add(e)
		}
		wait := time.After(time.Second)
	more:
		for body.Len() < most {
			select {
			case e := <-lines:
				add(e)
			case <-wait:
				break more
			case <-ctx.Done():
				return
			}
		}
		for pause := time.Second; ; pause = min(2*pause, 30*time.Second) {
			err := post(ctx, s.URL, "application/stream+json", body.Bytes())
			if err == nil {
				break
			}
			s.Log.Debug("send logs", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
		}
		s.mark(upTo)
		body.Reset()
		clear(upTo)
	}
}

func (s *Shipper) mark(upTo map[string]time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, at := range upTo {
		if at.After(s.sent[id]) {
			s.sent[id] = at
		}
	}
	s.store()
}

func (s *Shipper) store() {
	b, _ := json.Marshal(s.sent)
	tmp := s.Path + ".tmp"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, s.Path)
	}
	if err != nil {
		s.Log.Warn("keep how far the logs were sent", "err", err)
	}
}

// forget drops containers that are gone.
func (s *Shipper) forget(obs []runtime.Observed) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.sent)
	gone := func(id string, _ time.Time) bool {
		return !slices.ContainsFunc(obs, func(o runtime.Observed) bool { return o.ID == id })
	}
	maps.DeleteFunc(s.sent, gone)
	maps.DeleteFunc(s.read, gone)
	if len(s.sent) != n {
		s.store()
	}
}
