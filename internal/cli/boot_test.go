package cli

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBootHandlerSaysWhyUntilReady(t *testing.T) {
	b := &bootHandler{}
	tries := 0
	go func() {
		_, _ = retryUntil(context.Background(), time.Millisecond, b, slog.New(slog.DiscardHandler), "open database",
			func(context.Context) (int, error) {
				tries++
				if tries < 3 {
					return 0, errors.New(`dial tcp: lookup nowhere: no such host`)
				}
				return 1, nil
			})
	}()
	deadline := time.Now().Add(5 * time.Second)
	var rec *httptest.ResponseRecorder
	for time.Now().Before(deadline) {
		rec = httptest.NewRecorder()
		b.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if strings.Contains(rec.Body.String(), "no such host") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"db":"dial tcp: lookup nowhere: no such host"`) {
		t.Fatalf("healthz while waiting: %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	b.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/events", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "waiting for the database") {
		t.Fatalf("api while waiting: %d %s", rec.Code, rec.Body)
	}
	b.ready(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	rec = httptest.NewRecorder()
	b.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("after ready: %d", rec.Code)
	}
}

func TestRetryUntilStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := retryUntil(ctx, 5*time.Millisecond, &bootHandler{}, slog.New(slog.DiscardHandler), "x",
		func(context.Context) (int, error) { return 0, errors.New("down") })
	if err == nil || err.Error() != "down" {
		t.Fatalf("err %v", err)
	}
}

func TestBootHandlerStampsRelease(t *testing.T) {
	b := &bootHandler{release: "r7"}
	b.ready(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	rec := httptest.NewRecorder()
	b.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/agent/plan", nil))
	if rec.Header().Get("X-Zyphron-Release") != "r7" {
		t.Fatalf("headers %v", rec.Header())
	}
}
