package runtime

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

// maxLine is how much of a line is kept.
const maxLine = 4 << 10

// Logs hands each of the last tail lines container id wrote since then to line,
// oldest first per stream. The text is only valid during the call.
func (d *Docker) Logs(ctx context.Context, id string, since time.Time, tail int, line func(at time.Time, stderr bool, text []byte)) error {
	return d.logs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true,
		Since: since.UTC().Format(time.RFC3339Nano), Tail: strconv.Itoa(tail)}, line)
}

func (d *Docker) logs(ctx context.Context, id string, o client.ContainerLogsOptions, line func(at time.Time, stderr bool, text []byte)) error {
	info, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect %s: %w", id, err)
	}
	r, err := d.cli.ContainerLogs(ctx, id, o)
	if err != nil {
		return fmt.Errorf("logs of %s: %w", id, err)
	}
	defer func() { _ = r.Close() }()
	out := &lineWriter{each: func(at time.Time, b []byte) { line(at, false, b) }}
	errs := &lineWriter{each: func(at time.Time, b []byte) { line(at, true, b) }}
	if info.Container.Config != nil && info.Container.Config.Tty {
		_, err = io.Copy(out, r) // a terminal has one stream, without headers
	} else {
		_, err = stdcopy.StdCopy(out, errs, r)
	}
	out.end()
	errs.end()
	if err != nil {
		return fmt.Errorf("logs of %s: %w", id, err)
	}
	return nil
}

// Follow hands line everything container id writes from since on, until it
// stops or ctx ends. A line func that blocks holds the reading up, not the
// container.
func (d *Docker) Follow(ctx context.Context, id string, since time.Time, line func(at time.Time, stderr bool, text []byte)) error {
	return d.logs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true, Follow: true,
		Since: since.UTC().Format(time.RFC3339Nano)}, line)
}

// lineWriter cuts a stream into lines, each starting with Docker's timestamp.
type lineWriter struct {
	each func(at time.Time, text []byte)
	buf  []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, whole := bytes.Cut(p, []byte("\n"))
		if room := maxLine + 64 - len(w.buf); room > 0 {
			w.buf = append(w.buf, part[:min(len(part), room)]...)
		}
		if whole {
			w.end()
		}
		p = rest
	}
	return n, nil
}

func (w *lineWriter) end() {
	if len(w.buf) == 0 {
		return
	}
	stamp, text, _ := bytes.Cut(w.buf, []byte(" "))
	if at, err := time.Parse(time.RFC3339Nano, string(stamp)); err == nil {
		w.each(at, bytes.TrimRight(text[:min(len(text), maxLine)], "\r"))
	}
	w.buf = w.buf[:0]
}
