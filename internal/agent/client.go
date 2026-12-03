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
	if body != nil {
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
	if body != nil {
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
	path := fmt.Sprintf("/v1/agent/plan?after=%d&wait=%d", after, int(wait.Seconds()))
	resp, err := c.do(ctx, http.MethodGet, path, nil, wait+10*time.Second)
	if err != nil {
		return p, false, fmt.Errorf("fetch plan: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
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
