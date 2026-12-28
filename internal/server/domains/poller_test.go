package domains

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
)

type memStore struct{ d map[string]*Domain }

func (m *memStore) Domains(context.Context) ([]Domain, error) {
	var out []Domain
	for _, d := range m.d {
		out = append(out, *d)
	}
	return out, nil
}

func (m *memStore) SetDomainStatus(_ context.Context, host, status, why string, at time.Time) error {
	d := m.d[host]
	d.CheckedAt, d.Why = at, why
	if status == StatusFailing && d.Status != StatusFailing {
		d.FailingSince = at
	}
	if status != StatusFailing {
		d.FailingSince = time.Time{}
	}
	d.Status = status
	return nil
}

type pollEnv struct {
	p         *Poller
	store     *memStore
	dns       fakeDNS
	now       time.Time
	events    []release.Event
	publishes int
}

func newPoll(t *testing.T) *pollEnv {
	t.Helper()
	e := &pollEnv{dns: fakeDNS{hosts: map[string][]string{}}, now: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
		store: &memStore{d: map[string]*Domain{"shop.example.com": {Host: "shop.example.com", Project: "shop", Status: StatusPending}}}}
	e.p = &Poller{Store: e.store, Verifier: verifier(e.dns), Grace: 72 * time.Hour, Recheck: 6 * time.Hour,
		Now:     func() time.Time { return e.now },
		Feed:    func(_ context.Context, evs []release.Event) { e.events = append(e.events, evs...) },
		Publish: func(context.Context) error { e.publishes++; return nil }}
	return e
}

func (e *pollEnv) point(ip string) { e.dns.hosts["shop.example.com"] = []string{ip} }

func (e *pollEnv) tick(t *testing.T, d time.Duration) {
	t.Helper()
	e.now = e.now.Add(d)
	if err := e.p.CheckAll(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (e *pollEnv) kinds() []string {
	var k []string
	for _, ev := range e.events {
		k = append(k, ev.Kind)
	}
	return k
}

func TestPollerVerifiesAndPublishes(t *testing.T) {
	e := newPoll(t)
	e.tick(t, time.Minute) // no records yet: stays pending, says why
	if d := e.store.d["shop.example.com"]; d.Status != StatusPending || d.Why == "" || e.publishes != 0 {
		t.Fatalf("before DNS: %+v, %d publishes", d, e.publishes)
	}
	e.point("203.0.113.7")
	e.tick(t, time.Minute)
	if d := e.store.d["shop.example.com"]; d.Status != StatusVerified || e.publishes != 1 || len(e.events) != 1 ||
		e.events[0].Kind != KindVerified {
		t.Fatalf("after DNS: %+v, %d publishes, %v", d, e.publishes, e.kinds())
	}
}

func TestPollerUnroutesAfterGrace(t *testing.T) {
	e := newPoll(t)
	e.point("203.0.113.7")
	e.tick(t, time.Minute)
	e.point("198.51.100.9") // moved elsewhere
	e.tick(t, 6*time.Hour)
	if d := e.store.d["shop.example.com"]; d.Status != StatusFailing || !Routed(d.Status) {
		t.Fatalf("first failure: %+v", d)
	}
	e.tick(t, 65*time.Hour) // failing for 65 h
	e.tick(t, 6*time.Hour)  // 71 h
	if d := e.store.d["shop.example.com"]; d.Status != StatusFailing || e.publishes != 1 {
		t.Fatalf("71 h: %+v, %d publishes", d, e.publishes)
	}
	e.tick(t, 6*time.Hour) // 77 h
	d := e.store.d["shop.example.com"]
	if d.Status != StatusPending || Routed(d.Status) || e.publishes != 2 {
		t.Fatalf("after grace: %+v, %d publishes", d, e.publishes)
	}
	want := []string{KindVerified, KindFailing, KindUnrouted}
	if got := e.kinds(); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("events %v, want %v", got, want)
	}
}

func TestPollerRecoveryInsideGrace(t *testing.T) {
	e := newPoll(t)
	e.point("203.0.113.7")
	e.tick(t, time.Minute)
	e.point("198.51.100.9")
	e.tick(t, 6*time.Hour)
	e.point("203.0.113.7")
	e.tick(t, 6*time.Hour)
	if d := e.store.d["shop.example.com"]; d.Status != StatusVerified || !d.FailingSince.IsZero() || e.publishes != 1 {
		t.Fatalf("recovered: %+v, %d publishes", d, e.publishes)
	}
}

// Verified domains are checked every Recheck, pending ones every tick.
func TestPollerRechecksVerifiedRarely(t *testing.T) {
	e := newPoll(t)
	e.point("203.0.113.7")
	e.tick(t, time.Minute)
	e.point("198.51.100.9")
	e.tick(t, time.Hour)
	if d := e.store.d["shop.example.com"]; d.Status != StatusVerified {
		t.Fatalf("checked again after 1 h: %+v", d)
	}
	_ = netip.Addr{}
}

type countStore struct{ asked chan struct{} }

func (c countStore) Domains(context.Context) ([]Domain, error) {
	c.asked <- struct{}{}
	return nil, nil
}
func (countStore) SetDomainStatus(context.Context, string, string, string, time.Time) error {
	return nil
}

// A new domain is not left waiting for the next minute.
func TestPollerChecksANewDomainAtOnce(t *testing.T) {
	added, asked := make(chan struct{}, 1), make(chan struct{})
	p := Poller{Store: countStore{asked}, Added: added}
	go p.Run(t.Context())
	<-asked // the check at start
	added <- struct{}{}
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("not checked")
	}
}
