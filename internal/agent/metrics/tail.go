// Package metrics turns Caddy's JSON access log into per-upstream request,
// error and latency numbers for release analysis.
package metrics

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"strings"
	"time"
)

// Sample is one proxied request.
type Sample struct {
	Upstream string // host:port Caddy dialled
	Status   int
	Duration time.Duration
	At       time.Time
	// Stream marks a websocket or an event stream: Duration is how long it was
	// open, not how long the visitor waited.
	Stream bool
}

type accessLine struct {
	TS       *float64 `json:"ts"`
	Status   int      `json:"status"`
	Duration *float64 `json:"duration"`
	Upstream string   `json:"upstream"`
	Headers  struct {
		ContentType []string `json:"Content-Type"`
	} `json:"resp_headers"`
}

// Parse reads one access log line. It returns false for lines that cannot be
// judged: malformed JSON, requests that reached no upstream, requests the
// client aborted (status 0) and lines without timing.
func Parse(line []byte) (Sample, bool) {
	var l accessLine
	if err := json.Unmarshal(line, &l); err != nil {
		return Sample{}, false
	}
	if l.Upstream == "" || l.Status == 0 || l.Duration == nil || l.TS == nil {
		return Sample{}, false
	}
	sec, frac := math.Modf(*l.TS)
	return Sample{
		Upstream: l.Upstream,
		Status:   l.Status,
		Duration: time.Duration(*l.Duration * float64(time.Second)),
		At:       time.Unix(int64(sec), int64(frac*1e9)),
		Stream: l.Status == http.StatusSwitchingProtocols ||
			len(l.Headers.ContentType) > 0 && strings.HasPrefix(l.Headers.ContentType[0], "text/event-stream"),
	}, true
}

// PollEvery is how often Tail looks for new lines and rotation.
var PollEvery = 100 * time.Millisecond

// Tail sends a Sample for every judgeable line appended to path, until ctx
// ends. It starts at the end of an existing file, reads a file that appears
// later from its beginning, and follows rotation (rename and recreate, or
// truncation) without losing or repeating lines.
func Tail(ctx context.Context, path string, out chan<- Sample) error {
	var (
		f       *os.File
		info    os.FileInfo
		r       *bufio.Reader
		partial []byte
		offset  int64
	)
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	open := func(atEnd bool) error {
		nf, err := os.Open(path)
		if err != nil {
			return err
		}
		ni, err := nf.Stat()
		if err != nil {
			_ = nf.Close()
			return err
		}
		offset = 0
		if atEnd {
			if offset, err = nf.Seek(0, io.SeekEnd); err != nil {
				_ = nf.Close()
				return err
			}
		}
		if f != nil {
			_ = f.Close()
		}
		f, info, r, partial = nf, ni, bufio.NewReaderSize(nf, 64<<10), nil
		return nil
	}
	// drain reads every complete line available now.
	drain := func() error {
		for {
			chunk, err := r.ReadBytes('\n')
			offset += int64(len(chunk))
			if len(chunk) > 0 {
				partial = append(partial, chunk...)
				if partial[len(partial)-1] == '\n' {
					if s, ok := Parse(bytes.TrimSpace(partial)); ok {
						select {
						case out <- s:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					partial = partial[:0]
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}

	if err := open(true); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for {
		if f != nil {
			if err := drain(); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			cur, err := os.Stat(path)
			switch {
			case err == nil && !os.SameFile(cur, info):
				// Rotated: finish the old file (lines written right before the
				// rename), then read the new one from its start.
				if err := drain(); err != nil && ctx.Err() == nil {
					return err
				}
				if err := open(false); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			case err == nil && cur.Size() < offset:
				// Truncated in place.
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					return err
				}
				offset, partial = 0, nil
				r.Reset(f)
			}
		} else if err := open(false); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(PollEvery):
		}
	}
}
