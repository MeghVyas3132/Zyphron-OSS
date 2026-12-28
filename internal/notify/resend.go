package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Resend sends email through the Resend API. The key is read from KeyFile on
// every send, so it can be rotated without a restart.
type Resend struct {
	KeyFile string
	Key     string // used when there is no KeyFile
	BaseURL string // default https://api.resend.com
	HTTP    *http.Client
}

// Send implements Mailer.
func (r *Resend) Send(ctx context.Context, m Message) error {
	key := []byte(r.Key)
	if r.KeyFile != "" {
		var err error
		if key, err = os.ReadFile(r.KeyFile); err != nil {
			return fmt.Errorf("resend key: %w", err)
		}
	}
	body, err := json.Marshal(map[string]any{"from": m.From, "to": m.To, "subject": m.Subject, "text": m.Text})
	if err != nil {
		return err
	}
	base := r.BaseURL
	if base == "" {
		base = "https://api.resend.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/emails", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(key)))
	req.Header.Set("Content-Type", "application/json")
	if m.ID != "" {
		req.Header.Set("Idempotency-Key", m.ID) // a retry after a lost reply is not sent twice
	}
	hc := r.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("resend: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		err := fmt.Errorf("resend: %s: %s", resp.Status, strings.TrimSpace(string(b)))
		if c := resp.StatusCode; c/100 == 4 && c != http.StatusRequestTimeout && c != http.StatusTooManyRequests {
			return Permanent(err)
		}
		return err
	}
	return nil
}
