package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/agent/resources"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func oomPlan() plan.Plan {
	return plan.Plan{Services: []plan.Service{{Project: "shop", Name: "web",
		Stable: &plan.Version{ReleaseID: "r1", Container: plan.Container{Image: "web:1", MemoryMB: 256}}}}}
}

func TestOOMKillsRaiseThroughTheServer(t *testing.T) {
	h := &oomHandler{Rule: resources.NewOOMRule(), Headroom: func() int { return 4096 }}
	var asked []string
	h.Raise = func(_ context.Context, svc string, mb int, why string) error {
		asked = append(asked, svc)
		if mb != 384 || !strings.Contains(why, "3 times") {
			t.Errorf("raise %s to %d: %s", svc, mb, why)
		}
		return nil
	}
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var evs []string
	for i := 0; i < 3; i++ {
		for _, e := range h.Kill(context.Background(), oomPlan(), "shop-web", at.Add(time.Duration(i)*time.Minute)) {
			evs = append(evs, e.Kind)
		}
	}
	if len(asked) != 1 || len(evs) != 0 { // the server records resource.raised itself
		t.Fatalf("asked %v, events %v", asked, evs)
	}
}

func TestOOMRefusedRaiseOpensIncident(t *testing.T) {
	h := &oomHandler{Rule: resources.NewOOMRule(), Headroom: func() int { return 4096 },
		Raise: func(context.Context, string, int, string) error {
			return errors.New("server: 409: not enough memory: running services would need 2100 MB")
		}}
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	h.Kill(context.Background(), oomPlan(), "shop-web", at)
	h.Kill(context.Background(), oomPlan(), "shop-web", at)
	evs := h.Kill(context.Background(), oomPlan(), "shop-web", at)
	if len(evs) != 1 || evs[0].Kind != KindIncidentOOM || evs[0].Service != "shop-web" || !strings.Contains(evs[0].Message, "not enough memory") {
		t.Fatalf("events %+v", evs)
	}
}

func TestOOMWithoutHeadroomOpensIncident(t *testing.T) {
	h := &oomHandler{Rule: resources.NewOOMRule(), Headroom: func() int { return 50 },
		Raise: func(context.Context, string, int, string) error { t.Fatal("raised without headroom"); return nil }}
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	var evs []string
	for i := 0; i < 3; i++ {
		for _, e := range h.Kill(context.Background(), oomPlan(), "shop-web", at) {
			evs = append(evs, e.Kind+": "+e.Message)
		}
	}
	if len(evs) != 1 || !strings.Contains(evs[0], "headroom") {
		t.Fatalf("events %v", evs)
	}
	// A container that is not a plan service (a system component) is ignored.
	if evs := h.Kill(context.Background(), oomPlan(), "zyphron-caddy", at); len(evs) != 0 {
		t.Fatalf("system component: %+v", evs)
	}
}

func TestHeadroomFromMeminfo(t *testing.T) {
	mem := "MemTotal:       24576000 kB\nMemFree:         1000000 kB\nMemAvailable:    3145728 kB\n"
	if got := headroomMB(strings.NewReader(mem)); got != 3072-512 { // available less a 512 MB reserve
		t.Fatalf("headroom %d", got)
	}
	if got := headroomMB(strings.NewReader("garbage")); got != 0 {
		t.Fatalf("unreadable: %d", got)
	}
}

// A raise the server did not make is asked for again, and nobody is told that
// there was one.
func TestOOMFailedRaiseIsNoRaise(t *testing.T) {
	asked := 0
	h := &oomHandler{Rule: resources.NewOOMRule(), Headroom: func() int { return 4096 },
		Raise: func(context.Context, string, int, string) error { asked++; return errors.New("connection refused") }}
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	for i := range 6 {
		for _, e := range h.Kill(context.Background(), oomPlan(), "shop-web", at.Add(time.Duration(i)*time.Minute)) {
			if strings.Contains(e.Message, "already raised") {
				t.Fatal(e.Message)
			}
		}
	}
	if asked != 2 {
		t.Fatalf("asked %d times", asked)
	}
}

// An app that is killed all day is one email, not one for every three kills.
func TestOOMIncidentIsNotRepeated(t *testing.T) {
	h := &oomHandler{Rule: resources.NewOOMRule(), Headroom: func() int { return 0 }}
	at := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	n := 0
	for i := range 25 * 60 {
		n += len(h.Kill(t.Context(), oomPlan(), "shop-web", at.Add(time.Duration(i)*time.Minute)))
	}
	if n != 2 {
		t.Fatalf("%d incidents in 25 hours", n)
	}
}
