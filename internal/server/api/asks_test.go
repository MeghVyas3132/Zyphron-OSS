package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func TestAsksReachTheAgentAndComeBack(t *testing.T) {
	a := newAsks()
	// Somebody who gave up is not answered for.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.ask(gone, plan.Ask{}); !errors.Is(err, errAskTimeout) {
		t.Fatal(err)
	}
	go func() {
		q, ok := a.next(t.Context())
		if !ok || q.Logs == nil || q.Logs.Search != "x" {
			t.Errorf("asked %+v", q)
		}
		if a.answer("another", plan.Answer{}) {
			t.Error("an answer nobody asked for was taken")
		}
		if !a.answer(q.ID, plan.Answer{Logs: &plan.LogAnswer{More: true}}) || a.answer(q.ID, plan.Answer{}) {
			t.Error("want exactly one answer taken")
		}
	}()
	if r, err := a.ask(t.Context(), plan.Ask{Logs: &plan.LogQuery{Search: "x"}}); err != nil || !r.Logs.More {
		t.Fatalf("%+v %v", r, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if q, ok := a.next(ctx); ok {
		t.Fatalf("a question from nobody: %+v", q)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.open) != 0 {
		t.Fatalf("%d questions kept", len(a.open))
	}
}
