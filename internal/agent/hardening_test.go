package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// The caretaker reads the services while the loop takes a newer plan: after a
// restart both used the stored plan's own slice (fails under -race).
func TestNewPlanWhileTheCaretakerReads(t *testing.T) {
	srv, _ := planServer(t, http.StatusOK, validPlan(4))
	c := cfg(t, srv.URL, runtime.NewFake(), &recordingProxy{})
	if err := (Store{Path: c.StatePath}).Save(validPlan(3)); err != nil {
		t.Fatal(err)
	}
	c.Care = &Caretaker{Every: 50 * time.Microsecond}
	runFor(t, c, 500*time.Millisecond)
	if p, _, _ := (Store{Path: c.StatePath}).Load(); p.Revision != 4 {
		t.Fatalf("the newer plan was not applied: revision %d", p.Revision)
	}
}

// The server refuses a body over 1 MiB, and would every time it is sent again.
func TestDeliveriesStayUnderTheServersLimit(t *testing.T) {
	const limit = 1 << 20
	got := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			http.Error(w, "too large", http.StatusBadRequest)
			return
		}
		var evs []release.Event
		if err := json.Unmarshal(b, &evs); err != nil || len(evs) == 0 {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		got += len(evs)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	q := &EventQueue{Dir: t.TempDir()}
	var evs []release.Event
	for i := range 150 {
		evs = append(evs, release.Event{ID: fmt.Sprint(i), Service: "demo-web", Kind: KindCronFailed, Message: strings.Repeat("\x01", 2048)})
	}
	if err := q.Put(evs); err != nil {
		t.Fatal(err)
	}
	if err := q.Deliver(context.Background(), Client{BaseURL: srv.URL, Token: "agent-t"}); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(q.Dir); got != len(evs) || len(left) != 0 {
		t.Fatalf("delivered %d of %d, %d left", got, len(evs), len(left))
	}
}

// Docker being asked to stop or restart must not take the agent with it, and
// systemd must never stop trying to start it.
func TestUnitsKeepRunning(t *testing.T) {
	for _, u := range []string{"zyphron-agent", "zyphron-server", "zyphron-watch"} {
		b, err := os.ReadFile("../../deploy/systemd/" + u + ".service")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "Requires=docker") {
			t.Errorf("%s stops for good when Docker is stopped", u)
		}
		if !strings.Contains(string(b), "StartLimitIntervalSec=0") {
			t.Errorf("%s: systemd gives up after five quick failures", u)
		}
	}
}

// Apps that fail together (a database they share) are not restarted together:
// all of them starting at once is what takes a small server down.
func TestCareSpreadsRestartsOut(t *testing.T) {
	w := newWard(t, svc("a", 1), svc("b", 1), svc("c", 1), svc("ok", 1))
	w.pass(5 * time.Minute)
	for _, n := range []string{"a", "b", "c"} {
		w.codes["shop-"+n+"-r1-1"] = 500
	}
	most, before := 0, w.restarts()
	for range 12 {
		n := w.restarts()
		w.pass(15 * time.Second)
		most = max(most, w.restarts()-n)
	}
	if most != 1 || w.restarts()-before != 3 {
		t.Fatalf("%d restarts, up to %d at a time; want each app once, one at a time", w.restarts()-before, most)
	}
}
