package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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

// A stopping server must not wait for the agent's long polls.
func TestStoppingEndsLongPolls(t *testing.T) {
	done := make(chan struct{})
	s := &server{asks: newAsks(), done: done}
	ended := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		s.nextAsk(w, httptest.NewRequest(http.MethodGet, "/v1/agent/asks?wait=60", nil))
		ended <- w.Code
	}()
	close(done)
	select {
	case code := <-ended:
		if code != http.StatusNoContent {
			t.Fatalf("status %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
}

// Questions nobody waits for any more do not keep the next one out.
func TestAbandonedQuestionsMakeRoom(t *testing.T) {
	a := newAsks()
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for range cap(a.queue) {
		if !a.push(&ask{gone: gone.Done()}) {
			t.Fatal("full too early")
		}
	}
	if !a.push(&ask{Ask: plan.Ask{ID: "x"}, gone: t.Context().Done()}) {
		t.Fatal("the abandoned ones stay")
	}
	if q, ok := a.next(t.Context()); !ok || q.ID != "x" {
		t.Fatal(q, ok)
	}
}
