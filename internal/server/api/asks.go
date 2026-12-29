package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

// asks passes the owner's questions to the agent and its answers back. They
// live in memory: while Zyphron replaces its own server a question can reach
// the copy the agent does not listen to, and is then asked again by the owner.
type asks struct {
	queue chan *ask
	mu    sync.Mutex
	open  map[string]*ask
}

type ask struct {
	plan.Ask
	gone  <-chan struct{} // closed when nobody waits any more
	reply chan plan.Answer
}

func newAsks() *asks { return &asks{queue: make(chan *ask, 64), open: map[string]*ask{}} }

// askTime is how long the owner waits: the agent's own limit and the way there.
const askTime = 15 * time.Second

var (
	errAskTimeout = errors.New("the agent did not answer; zyphron status says whether it runs")
	errAskBusy    = errors.New("the agent has too many questions to answer already; try again in a moment")
)

func (a *asks) ask(ctx context.Context, q plan.Ask) (plan.Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, askTime)
	defer cancel()
	q.ID = rand.Text()
	p := &ask{Ask: q, gone: ctx.Done(), reply: make(chan plan.Answer, 1)}
	a.mu.Lock()
	a.open[q.ID] = p
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.open, q.ID)
		a.mu.Unlock()
	}()
	if !a.push(p) {
		return plan.Answer{}, errAskBusy
	}
	select {
	case r := <-p.reply:
		if r.Error != "" {
			return r, errors.New(r.Error)
		}
		return r, nil
	case <-ctx.Done():
		return plan.Answer{}, errAskTimeout
	}
}

// push queues p. While the agent is away the queue fills with questions nobody
// waits for any more: those make room.
func (a *asks) push(p *ask) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for range cap(a.queue) + 1 {
		select {
		case a.queue <- p:
			return true
		default:
		}
		select {
		case old := <-a.queue:
			select {
			case <-old.gone:
			default:
				select {
				case a.queue <- old:
				default:
				}
			}
		default:
		}
	}
	return false
}

// next waits for a question somebody still waits for.
func (a *asks) next(ctx context.Context) (plan.Ask, bool) {
	for {
		select {
		case p := <-a.queue:
			select {
			case <-p.gone:
			default:
				return p.Ask, true
			}
		case <-ctx.Done():
			return plan.Ask{}, false
		}
	}
}

func (a *asks) answer(id string, r plan.Answer) bool {
	a.mu.Lock()
	p := a.open[id]
	delete(a.open, id)
	a.mu.Unlock()
	if p == nil {
		return false
	}
	p.reply <- r
	return true
}

// longPoll is the context of a request that may wait seconds for news. A
// stopping server ends it, so the next one starts at once.
func (s *server) longPoll(r *http.Request, seconds int) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(seconds)*time.Second)
	if s.done == nil {
		return ctx, cancel
	}
	go func() {
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func (s *server) nextAsk(w http.ResponseWriter, r *http.Request) {
	wait, err := strconv.Atoi(r.URL.Query().Get("wait"))
	if err != nil || wait < 0 || wait > 60 {
		writeError(w, http.StatusBadRequest, "wait must be 0..60 seconds")
		return
	}
	ctx, cancel := s.longPoll(r, wait)
	defer cancel()
	if q, ok := s.asks.next(ctx); ok {
		writeJSON(w, http.StatusOK, q)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) putAnswer(w http.ResponseWriter, r *http.Request) {
	var a plan.Answer
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&a); err != nil {
		writeError(w, http.StatusBadRequest, "answer: "+err.Error())
		return
	}
	if !s.asks.answer(r.PathValue("id"), a) {
		writeError(w, http.StatusNotFound, "nobody waits for this answer")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) askFailed(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errAskTimeout):
		writeError(w, http.StatusGatewayTimeout, err.Error())
	case errors.Is(err, errAskBusy):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	}
}

// containers is everything on the machine, running or not, as it is now.
func (s *server) containers(w http.ResponseWriter, r *http.Request) {
	a, err := s.asks.ask(r.Context(), plan.Ask{})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	if a.Containers == nil {
		a.Containers = []plan.ContainerInfo{}
	}
	writeJSON(w, http.StatusOK, a.Containers)
}

// logs is the latest output of a service's copies or of one container.
func (s *server) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	subject, err := MetricSubject(q.Get("of"))
	if err != nil || subject == plan.SubjectHost {
		writeError(w, http.StatusBadRequest, "of must be <project>/<service> or container:<name>")
		return
	}
	lq := plan.LogQuery{Subject: subject, Since: time.Now().Add(-time.Hour), Search: strings.TrimSpace(q.Get("search")), Limit: 200}
	if v := q.Get("last"); v != "" {
		span, err := ParseSpan(v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "last: "+err.Error())
			return
		}
		lq.Since = time.Now().Add(-span)
	}
	if v := q.Get("after"); v != "" { // following: only what came since the last line seen
		at, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "after must be a time such as 2026-01-31T12:00:00.123Z")
			return
		}
		lq.Since = at.Add(1)
	}
	if v := q.Get("limit"); v != "" {
		if lq.Limit, err = strconv.Atoi(v); err != nil || lq.Limit < 1 || lq.Limit > 2000 {
			writeError(w, http.StatusBadRequest, "limit must be 1..2000")
			return
		}
	}
	if len(lq.Search) > 200 {
		writeError(w, http.StatusBadRequest, "search for at most 200 characters")
		return
	}
	a, err := s.asks.ask(r.Context(), plan.Ask{Logs: &lq})
	if err != nil {
		s.askFailed(w, err)
		return
	}
	if a.Logs == nil {
		a.Logs = &plan.LogAnswer{}
	}
	if a.Logs.Lines == nil {
		a.Logs.Lines = []plan.LogLine{}
	}
	writeJSON(w, http.StatusOK, a.Logs)
}
