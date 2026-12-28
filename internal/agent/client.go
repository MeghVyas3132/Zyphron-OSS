package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/usage"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// ErrServerBehind means the server's newest plan is older than the agent's (the
// server's database was reset or restored from an older backup).
var ErrServerBehind = errors.New("server is behind the agent")

// Client is the agent's view of the server API.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func (c Client) do(ctx context.Context, method, path string, body any, timeout time.Duration) (*http.Response, error) {
	var r io.Reader
	raw, isRaw := body.([]byte)
	switch {
	case isRaw:
		r = bytes.NewReader(raw)
	case body != nil:
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if isRaw {
		req.Header.Set("Content-Type", "application/octet-stream")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: timeout}
	}
	return hc.Do(req)
}

// FetchPlan long-polls for a plan newer than after. ok is false when the server
// had nothing newer within wait.
func (c Client) FetchPlan(ctx context.Context, after int64, wait time.Duration) (p plan.Plan, ok bool, err error) {
	p, ok, _, err = c.FetchPlanServed(ctx, after, wait)
	return p, ok, err
}

// ReleaseHeader names the release of Zyphron's own server that answered (self-deploy).
const ReleaseHeader = "X-Zyphron-Release"

// FetchPlanServed is FetchPlan plus the release of the server that answered
// ("" for a server not deployed by Zyphron itself).
func (c Client) FetchPlanServed(ctx context.Context, after int64, wait time.Duration) (p plan.Plan, ok bool, servedBy string, err error) {
	path := fmt.Sprintf("/v1/agent/plan?after=%d&wait=%d", after, int(wait.Seconds()))
	resp, err := c.do(ctx, http.MethodGet, path, nil, wait+10*time.Second)
	if err != nil {
		return p, false, "", fmt.Errorf("fetch plan: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	servedBy = resp.Header.Get(ReleaseHeader)
	p, ok, err = decodePlan(resp)
	return p, ok, servedBy, err
}

func decodePlan(resp *http.Response) (p plan.Plan, ok bool, err error) {
	switch resp.StatusCode {
	case http.StatusNoContent:
		return p, false, nil
	case http.StatusOK:
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&p); err != nil {
			return p, false, fmt.Errorf("decode plan: %w", err)
		}
		return p, true, nil
	case http.StatusConflict:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return p, false, fmt.Errorf("%w: %s", ErrServerBehind, strings.TrimSpace(string(b)))
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return p, false, fmt.Errorf("fetch plan: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
}

// ReportStatus sends the result of a reconcile pass.
func (c Client) ReportStatus(ctx context.Context, st plan.Status) error {
	resp, err := c.do(ctx, http.MethodPost, "/v1/agent/status", st, 10*time.Second)
	if err != nil {
		return fmt.Errorf("report status: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("report status: %s", resp.Status)
	}
	return nil
}

// ClaimJob long-polls for a job to run. ok is false when none was queued within wait.
func (c Client) ClaimJob(ctx context.Context, wait time.Duration) (j plan.Job, ok bool, err error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/v1/agent/jobs?wait=%d", int(wait.Seconds())), nil, wait+10*time.Second)
	if err != nil {
		return j, false, fmt.Errorf("claim job: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return j, false, nil
	case http.StatusOK:
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&j); err != nil {
			return j, false, fmt.Errorf("decode job: %w", err)
		}
		return j, true, nil
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return j, false, fmt.Errorf("claim job: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
}

// JobLog sends a chunk of a job's output (none is a heartbeat). cancelled
// means stop the job; a job the server no longer runs returns plan.ErrNoJob.
func (c Client) JobLog(ctx context.Context, id string, chunk []byte) (cancelled bool, err error) {
	resp, err := c.do(ctx, http.MethodPost, "/v1/agent/jobs/"+id+"/logs", chunk, 30*time.Second)
	if err != nil {
		return false, fmt.Errorf("job log: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		var ack struct {
			Cancelled bool `json:"cancelled"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&ack); err != nil {
			return false, fmt.Errorf("job log: %w", err)
		}
		return ack.Cancelled, nil
	case http.StatusNotFound:
		return false, plan.ErrNoJob
	default:
		return false, fmt.Errorf("job log: %s", resp.Status)
	}
}

// JobResult reports how a job ended.
func (c Client) JobResult(ctx context.Context, id string, res plan.JobResult) error {
	resp, err := c.do(ctx, http.MethodPost, "/v1/agent/jobs/"+id+"/result", res, 30*time.Second)
	if err != nil {
		return fmt.Errorf("job result: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return plan.ErrNoJob
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("job result: %s", resp.Status)
	}
	return nil
}

// PostMetrics sends minutes of metric points to the server.
func (c Client) PostMetrics(ctx context.Context, ps []plan.MetricPoint) error {
	resp, err := c.do(ctx, http.MethodPost, "/v1/agent/metrics", ps, 20*time.Second)
	if err != nil {
		return fmt.Errorf("post metrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		return fmt.Errorf("post metrics: %w: %s", usage.ErrRefused, resp.Status)
	}
	return fmt.Errorf("post metrics: %s", resp.Status)
}

// NextAsk long-polls for a question from the owner. ok is false when none came within wait.
func (c Client) NextAsk(ctx context.Context, wait time.Duration) (q plan.Ask, ok bool, err error) {
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/v1/agent/asks?wait=%d", int(wait.Seconds())), nil, wait+10*time.Second)
	if err != nil {
		return q, false, fmt.Errorf("next question: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return q, false, nil
	case http.StatusOK:
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&q); err != nil {
			return q, false, fmt.Errorf("next question: %w", err)
		}
		return q, true, nil
	}
	return q, false, fmt.Errorf("next question: %s", resp.Status)
}

// SendAnswer answers question id.
func (c Client) SendAnswer(ctx context.Context, id string, a plan.Answer) error {
	resp, err := c.do(ctx, http.MethodPost, "/v1/agent/asks/"+id, a, 20*time.Second)
	if err != nil {
		return fmt.Errorf("answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound { // 404: nobody waits any more
		return fmt.Errorf("answer: %s", resp.Status)
	}
	return nil
}
