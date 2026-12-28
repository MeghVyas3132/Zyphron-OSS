package agent

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/usage"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/backup"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/compose"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// logReader is a Runtime that can read what containers wrote.
type logReader interface {
	Logs(ctx context.Context, id string, since time.Time, tail int, line func(at time.Time, stderr bool, text []byte)) error
}

const (
	searchLines = 50_000  // of each container a search looks through
	answerBytes = 2 << 20 // of text in one answer
	answerTime  = 12 * time.Second
	maxLogLines = 2000
)

// answerLoop answers the server's questions, a few at a time.
func answerLoop(ctx context.Context, client func() (Client, bool), from answerer, log *slog.Logger) {
	busy := make(chan struct{}, 4)
	for ctx.Err() == nil {
		c, ok := client()
		if !ok {
			sleep(ctx, time.Second)
			continue
		}
		q, ok, err := c.NextAsk(ctx, 30*time.Second)
		if err != nil {
			if ctx.Err() == nil {
				log.Debug("no questions from the server", "err", err)
			}
			sleep(ctx, 5*time.Second)
			continue
		}
		if !ok {
			continue
		}
		select {
		case busy <- struct{}{}:
		case <-ctx.Done():
			return
		}
		go func() {
			defer func() { <-busy }()
			actx, cancel := context.WithTimeout(ctx, answerTime)
			a := from.answer(actx, q)
			cancel()
			if err := c.SendAnswer(ctx, q.ID, a); err != nil && ctx.Err() == nil {
				log.Debug("answer not delivered", "err", err)
			}
		}()
	}
}

// answerer is what the answers come from.
type answerer struct {
	rt      runtime.Runtime
	backups *backup.Scheduler // nil: this agent makes none
	reboot  *Rebooter
	clean   *Cleaner
	updates *Updates
	drills  *Drills
}

func (a answerer) answer(ctx context.Context, q plan.Ask) plan.Answer {
	if q.Backup != nil {
		if a.backups == nil {
			return plan.Answer{Backup: &plan.BackupStatus{}}
		}
		st, err := a.backups.Ask(ctx, *q.Backup)
		if err != nil {
			return plan.Answer{Error: err.Error()}
		}
		return plan.Answer{Backup: &st}
	}
	if q.Reboot != nil && a.reboot != nil {
		st, err := a.reboot.Ask(ctx, *q.Reboot)
		if err != nil {
			return plan.Answer{Error: err.Error()}
		}
		return plan.Answer{Reboot: &st}
	}
	if q.Disk != nil && a.clean != nil {
		st, err := a.clean.Disk(ctx, *q.Disk, 6*time.Second)
		if err != nil {
			return plan.Answer{Error: err.Error()}
		}
		return plan.Answer{Disk: &st}
	}
	if q.Update != nil && a.updates != nil {
		st, err := a.updates.Ask(ctx, *q.Update)
		if err != nil {
			return plan.Answer{Error: err.Error()}
		}
		return plan.Answer{Update: &st}
	}
	if q.Drill != nil && a.drills != nil {
		st, err := a.drills.Ask(*q.Drill)
		if err != nil {
			return plan.Answer{Error: err.Error()}
		}
		return plan.Answer{Drill: &st}
	}
	if q.Reboot != nil || q.Disk != nil || q.Update != nil || q.Drill != nil {
		return plan.Answer{Error: "this agent does not do that"}
	}
	if q.Power != nil {
		if err := power(ctx, a.rt, *q.Power); err != nil {
			return plan.Answer{Error: err.Error()}
		}
		return plan.Answer{}
	}
	if q.Existing != nil && q.Existing.App != "" {
		return readExisting(ctx, a.rt, q.Existing.App)
	}
	rt := a.rt
	cs, err := rt.List(ctx)
	if err != nil {
		return plan.Answer{Error: err.Error()}
	}
	if q.Existing != nil {
		return plan.Answer{Existing: compose.Apps(cs)}
	}
	if q.Logs == nil {
		out := plan.Answer{Containers: []plan.ContainerInfo{}}
		for _, o := range cs {
			out.Containers = append(out.Containers, plan.ContainerInfo{Name: o.Name, Subject: usage.SubjectOf(o), Image: o.Image,
				State: o.State, Status: o.Status, Managed: o.Labels[runtime.LabelManaged] == "true"})
		}
		slices.SortFunc(out.Containers, func(a, b plan.ContainerInfo) int { return strings.Compare(a.Name, b.Name) })
		return out
	}
	l, err := readLogs(ctx, rt, cs, *q.Logs)
	if err != nil {
		return plan.Answer{Error: err.Error()}
	}
	return plan.Answer{Logs: &l}
}

// escapes are colours and cursor movements: noise on a page, and in the owner's
// terminal a way for a visitor's text to do more than be read.
var escapes = regexp.MustCompile("\x1b(\\[[0-9;?]*[ -/]*[@-~]|\\][^\x07\x1b]*(\x07|\x1b\\\\)?|.)?")

// readLogs reads the latest lines of a subject's containers, stopped ones too:
// the last words of a copy that crashed are what one looks for.
func readLogs(ctx context.Context, rt runtime.Runtime, cs []runtime.Observed, q plan.LogQuery) (plan.LogAnswer, error) {
	lr, ok := rt.(logReader)
	if !ok {
		return plan.LogAnswer{}, errors.New("this agent cannot read logs")
	}
	q.Limit = min(max(q.Limit, 1), maxLogLines)
	tail := q.Limit + 1
	if q.Search != "" {
		tail = searchLines
	}
	want := bytes.ToLower([]byte(q.Search))
	out := plan.LogAnswer{Lines: []plan.LogLine{}}
	found := false
	for _, o := range cs {
		if usage.SubjectOf(o) != q.Subject {
			continue
		}
		found = true
		var lines []plan.LogLine
		read := 0
		err := lr.Logs(ctx, o.ID, q.Since, tail, func(at time.Time, stderr bool, text []byte) {
			read++
			if at.Before(q.Since) || len(want) > 0 && !bytes.Contains(bytes.ToLower(text), want) {
				return
			}
			lines = append(lines, plan.LogLine{At: at, Container: o.Name, Stderr: stderr, Text: clean(text)})
			if len(lines) > 2*maxLogLines { // the two streams come mixed: keep more than asked
				lines = append(lines[:0], lines[len(lines)-maxLogLines-1:]...)
				out.More = true
			}
		})
		if err != nil {
			if ctx.Err() != nil {
				err = errors.New("reading the logs took too long; ask for a shorter time")
			}
			return plan.LogAnswer{}, err
		}
		out.Unread = out.Unread || q.Search != "" && read >= searchLines
		out.Lines = append(out.Lines, lines...)
	}
	if !found {
		return plan.LogAnswer{}, errors.New("there is no such container on this server")
	}
	slices.SortStableFunc(out.Lines, func(a, b plan.LogLine) int { return cmp.Compare(a.At.UnixNano(), b.At.UnixNano()) })
	from, size := len(out.Lines), 0
	for from > 0 && len(out.Lines)-from < q.Limit && size < answerBytes {
		from--
		size += len(out.Lines[from].Text)
	}
	out.More = out.More || from > 0
	out.Lines = out.Lines[from:]
	return out, nil
}

func clean(text []byte) string {
	s := strings.ToValidUTF8(string(text), "\uFFFD")
	if strings.ContainsRune(s, 0x1b) {
		s = escapes.ReplaceAllString(s, "")
	}
	return strings.Map(func(r rune) rune {
		if r < ' ' && r != '\t' || r == 0x7f || r >= 0x80 && r < 0xa0 {
			return -1
		}
		return r
	}, s)
}
