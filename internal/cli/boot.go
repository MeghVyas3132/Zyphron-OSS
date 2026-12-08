package cli

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent"
)

// bootHandler answers while the server waits for its database: /healthz says
// 503 with the database error (the self-deploy keeper quotes it), everything
// else 503. Once ready, it hands every request to the real API.
type bootHandler struct {
	mu    sync.RWMutex
	next  http.Handler
	dbErr string
	// release, when this server was deployed by Zyphron itself
	// (ZYPHRON_SELF_RELEASE), stamps every answer for the self-deploy keeper.
	release string
}

func (b *bootHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if b.release != "" {
		w.Header().Set(agent.ReleaseHeader, b.release)
	}
	b.mu.RLock()
	next, dbErr := b.next, b.dbErr
	b.mu.RUnlock()
	if next != nil {
		next.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "2")
	w.WriteHeader(http.StatusServiceUnavailable)
	body := map[string]any{"ok": false, "db": dbErr}
	if r.URL.Path != "/healthz" {
		body = map[string]any{"error": "starting: waiting for the database"}
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (b *bootHandler) failing(err error) {
	b.mu.Lock()
	b.dbErr = err.Error()
	b.mu.Unlock()
}

func (b *bootHandler) ready(h http.Handler) {
	b.mu.Lock()
	b.next = h
	b.mu.Unlock()
}

// retryUntil calls try every `every` until it succeeds or ctx ends, telling
// boot (and the log) why it failed meanwhile.
func retryUntil[T any](ctx context.Context, every time.Duration, boot *bootHandler, log *slog.Logger, what string, try func(context.Context) (T, error)) (T, error) {
	for {
		v, err := try(ctx)
		if err == nil {
			return v, nil
		}
		boot.failing(err)
		log.Error(what+"; retrying", "err", err, "every", every)
		select {
		case <-ctx.Done():
			var zero T
			return zero, err
		case <-time.After(every):
		}
	}
}
