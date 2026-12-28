package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// ErrRefused means the server will never take these points.
var ErrRefused = errors.New("refused")

// Queue keeps minutes on disk until the server has them, so its downtime leaves
// no hole in the history. Past Max minutes (default two days) the oldest go.
type Queue struct {
	Dir string
	Max int
}

// Put stores one minute.
func (q *Queue) Put(ps []plan.MetricPoint) error {
	if len(ps) == 0 {
		return nil
	}
	b, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(q.Dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(q.Dir, fmt.Sprintf("%012d.json", ps[0].At.Unix()))
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	names, err := q.names()
	if err != nil {
		return err
	}
	limit := q.Max
	if limit == 0 {
		limit = 2 * 24 * 60
	}
	for len(names) > limit {
		_ = os.Remove(filepath.Join(q.Dir, names[0]))
		names = names[1:]
	}
	return nil
}

func (q *Queue) names() ([]string, error) {
	es, err := os.ReadDir(q.Dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []string
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out, nil
}

// Deliver sends the kept minutes, oldest first. Sending one twice is harmless.
func (q *Queue) Deliver(ctx context.Context, send func(context.Context, []plan.MetricPoint) error) error {
	names, err := q.names()
	if err != nil {
		return err
	}
	for part := range slices.Chunk(names, 10) {
		var ps []plan.MetricPoint
		for _, n := range part {
			b, err := os.ReadFile(filepath.Join(q.Dir, n))
			var one []plan.MetricPoint
			if err == nil && json.Unmarshal(b, &one) == nil {
				ps = append(ps, one...)
			}
		}
		if len(ps) > 0 {
			if err := send(ctx, ps); err != nil && !errors.Is(err, ErrRefused) {
				return err
			}
		}
		for _, n := range part {
			_ = os.Remove(filepath.Join(q.Dir, n))
		}
	}
	return nil
}
