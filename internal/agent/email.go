package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
)

// emailEvery is how soon the agent knows new email settings.
const emailEvery = 2 * time.Minute

// followEmail keeps the agent's copy of the email settings current. While the
// server is away the last copy counts.
func followEmail(ctx context.Context, k *mailconf.Keeper, client func() (Client, bool), every time.Duration, log *slog.Logger) {
	for {
		wait := every
		if c, ok := client(); !ok {
			wait = min(every, 10*time.Second)
		} else if s, known, err := c.fetchEmail(ctx); err != nil {
			log.Warn("email settings not fetched", "err", err)
		} else if known {
			if err := k.Sync(s); err != nil {
				log.Error("keep the email settings", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// fetchEmail asks for the settings; known is false for a server that has no
// such thing yet.
func (c Client) fetchEmail(ctx context.Context) (s mailconf.Settings, known bool, err error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/agent/email", nil, 10*time.Second)
	if err != nil {
		return s, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		return s, true, json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&s)
	case http.StatusNotFound:
		return s, false, nil
	}
	return s, false, fmt.Errorf("server: %s", resp.Status)
}
