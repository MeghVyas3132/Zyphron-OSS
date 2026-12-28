package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// talkers are containers with logs.
type talkers struct {
	runtime.Runtime
	list []runtime.Observed
	logs map[string][]plan.LogLine
}

func (t talkers) List(context.Context) ([]runtime.Observed, error) { return t.list, nil }

func (t talkers) Logs(_ context.Context, id string, since time.Time, tail int, line func(time.Time, bool, []byte)) error {
	ls := t.logs[id]
	for _, l := range ls[max(0, len(ls)-tail):] {
		if !l.At.Before(since) {
			line(l.At, l.Stderr, []byte(l.Text))
		}
	}
	return nil
}

func TestAnswers(t *testing.T) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	copyOf := map[string]string{runtime.LabelManaged: "true", runtime.LabelService: "shop-web", runtime.LabelRelease: "r1"}
	rt := talkers{logs: map[string][]plan.LogLine{}, list: []runtime.Observed{
		{ID: "1", Name: "shop-web-1", State: "running", Labels: copyOf}, {ID: "2", Name: "shop-web-2", State: "exited", Labels: copyOf},
		{ID: "3", Name: "db", State: "running"}}}
	for i := range 10 {
		id := fmt.Sprint(i%2 + 1)
		rt.logs[id] = append(rt.logs[id], plan.LogLine{At: at.Add(time.Duration(i) * time.Second), Text: fmt.Sprintf("line %d", i)})
	}
	rt.logs["2"] = append(rt.logs["2"], plan.LogLine{At: at.Add(time.Minute), Stderr: true, Text: "\x1b[31mPANIC\x1b[0m: \x1b]0;evil\x07out of \xffideas\x00"})
	ask := func(q plan.LogQuery) plan.LogAnswer {
		t.Helper()
		if q.Subject == "" {
			q.Subject = "s/shop-web"
		}
		a := answerer{rt: rt}.answer(t.Context(), plan.Ask{Logs: &q})
		if a.Error != "" || a.Logs == nil {
			t.Fatalf("%+v", a)
		}
		return *a.Logs
	}

	got := ask(plan.LogQuery{Limit: 4})
	if len(got.Lines) != 4 || !got.More || got.Lines[0].Text != "line 7" || got.Lines[1].Container != "shop-web-1" {
		t.Fatalf("latest lines of both copies in order: %+v", got)
	}
	if l := got.Lines[3]; l.Text != "PANIC: out of \uFFFDideas" || !l.Stderr || l.Container != "shop-web-2" {
		t.Fatalf("a crashed copy's last words: %+v", l)
	}
	if got := ask(plan.LogQuery{Limit: 50}); len(got.Lines) != 11 || got.More {
		t.Fatalf("all: %d, more %v", len(got.Lines), got.More)
	}
	if got := ask(plan.LogQuery{Limit: 50, Search: "panic"}); len(got.Lines) != 1 || got.Unread {
		t.Fatalf("search: %+v", got)
	}
	if got := ask(plan.LogQuery{Limit: 50, Since: at.Add(9*time.Second + 1)}); len(got.Lines) != 1 {
		t.Fatalf("following: %+v", got)
	}
	if a := (answerer{rt: rt}).answer(t.Context(), plan.Ask{Logs: &plan.LogQuery{Subject: "c/gone", Limit: 1}}); !strings.Contains(a.Error, "no such container") {
		t.Fatalf("%+v", a)
	}
	a := answerer{rt: rt}.answer(t.Context(), plan.Ask{})
	if len(a.Containers) != 3 || a.Containers[0].Subject != "c/db" || a.Containers[1].Subject != "s/shop-web" || !a.Containers[1].Managed || a.Containers[0].Managed {
		t.Fatalf("%+v", a.Containers)
	}
}
