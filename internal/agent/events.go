package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

// EventQueue keeps release events on disk until the server has them, so a
// release that runs while the server is down is reported when it returns.
// One file per event, named by its id; delivery deletes the files.
type EventQueue struct {
	Dir string
	mu  sync.Mutex // one delivery at a time
}

// maxBatch bounds one delivery request.
const maxBatch = 200

// Put stores events atomically.
func (q *EventQueue) Put(evs []release.Event) error {
	if len(evs) == 0 {
		return nil
	}
	if err := os.MkdirAll(q.Dir, 0o700); err != nil {
		return err
	}
	base := time.Now().UnixNano()
	for i, e := range evs {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		tmp, err := os.CreateTemp(q.Dir, ".tmp-*")
		if err != nil {
			return err
		}
		_, werr := tmp.Write(b)
		serr := tmp.Sync()
		cerr := tmp.Close()
		if err := errors.Join(werr, serr, cerr); err != nil {
			_ = os.Remove(tmp.Name())
			return err
		}
		// Enqueue time plus position keeps emit order across and within ticks.
		name := fmt.Sprintf("%020d-%04d-%s.json", base, i, safeName(e.ID))
		if err := os.Rename(tmp.Name(), filepath.Join(q.Dir, name)); err != nil {
			_ = os.Remove(tmp.Name())
			return err
		}
	}
	return nil
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == os.PathSeparator || r == 0 {
			return '_'
		}
		return r
	}, s)
}

// Deliver sends queued events in order and deletes those the server accepted.
// The server ignores ids it has seen, so a retry after a lost reply is safe.
func (q *EventQueue) Deliver(ctx context.Context, c Client) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	entries, err := os.ReadDir(q.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for len(names) > 0 {
		batch := names[:min(maxBatch, len(names))]
		names = names[len(batch):]
		evs := make([]release.Event, 0, len(batch))
		for _, n := range batch {
			b, err := os.ReadFile(filepath.Join(q.Dir, n))
			if err != nil {
				return err
			}
			var e release.Event
			if err := json.Unmarshal(b, &e); err != nil {
				_ = os.Remove(filepath.Join(q.Dir, n)) // unreadable: nothing to deliver
				continue
			}
			evs = append(evs, e)
		}
		if err := c.PostEvents(ctx, evs); err != nil {
			return err
		}
		for _, n := range batch {
			_ = os.Remove(filepath.Join(q.Dir, n))
		}
	}
	return nil
}

// PostEvents sends release events to the server.
func (c Client) PostEvents(ctx context.Context, evs []release.Event) error {
	resp, err := c.do(ctx, http.MethodPost, "/v1/agent/events", evs, 10*time.Second)
	if err != nil {
		return fmt.Errorf("post events: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("post events: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}
