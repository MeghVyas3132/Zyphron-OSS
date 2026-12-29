package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// memModel is the project model in memory, for tests without a database.
type memModel struct {
	Model // what no test needs yet
	store *fakeStore
	snap  compile.Snapshot
	n     int
}

// Snapshot is a copy, as the database's is.
func (m *memModel) Snapshot(context.Context) (compile.Snapshot, error) {
	var out compile.Snapshot
	b, err := json.Marshal(m.snap)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(b, &out)
}

func (m *memModel) LatestPlan(context.Context) (plan.Plan, error) {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()
	return m.store.plans[len(m.store.plans)-1], nil
}

func (m *memModel) project(name string) *compile.Project {
	i := slices.IndexFunc(m.snap.Projects, func(p compile.Project) bool { return p.Name == name })
	if i < 0 {
		return nil
	}
	return &m.snap.Projects[i]
}

func (m *memModel) PutService(_ context.Context, project string, s compile.Service) error {
	p := m.project(project)
	if p == nil {
		return fmt.Errorf("project %s: %w", project, compile.ErrNotFound)
	}
	if cur, ok := findService(m.snap, project, s.Name); ok {
		s.Stable, s.Candidate = cur.Stable, cur.Candidate
		*cur = s
		return nil
	}
	p.Services = append(p.Services, s)
	return nil
}

func (m *memModel) CreateRelease(_ context.Context, project, service, image, strategy string) (string, error) {
	m.n++
	s, _ := findService(m.snap, project, service)
	s.Candidate = &compile.Release{ID: fmt.Sprintf("r%d", m.n), Image: image, Strategy: strategy}
	return s.Candidate.ID, nil
}

func (m *memModel) LastEventAt(context.Context, string, string) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

// Adopted containers.

func (m *memModel) Adopt(_ context.Context, project string, a plan.Adopted) error {
	m.project(project).Adopted = append(m.project(project).Adopted, a)
	return nil
}

func (m *memModel) ListAdopted(_ context.Context, project string) ([]plan.Adopted, error) {
	return m.project(project).Adopted, nil
}

func (m *memModel) RecordAdopted(context.Context, map[string]plan.ObservedAdopted) (bool, error) {
	return false, nil
}

func (m *memModel) ForgetAdopted(_ context.Context, project, name string) error {
	p := m.project(project)
	p.Adopted = slices.DeleteFunc(p.Adopted, func(a plan.Adopted) bool { return a.Name == name })
	return nil
}

// running is a service with a release that serves.
func running(name string, port int) compile.Service {
	return compile.Service{Name: name, Port: port, Replicas: 1, Stable: &compile.Release{ID: "r0" + name, Image: "img/" + name}}
}

type memEnv struct {
	*memModel
	t *testing.T
	h http.Handler
}

func newMemEnv(t *testing.T, projects ...compile.Project) *memEnv {
	t.Helper()
	m := &memModel{store: newFake(), snap: compile.Snapshot{Projects: projects}}
	h := NewWith(Config{Store: m.store, Model: m, Adopted: m,
		Base: compile.Base{Domain: "zyphron.example", Network: "zyphron", DefaultMemoryMB: 256, PublicIP: netip.MustParseAddr("203.0.113.7")}})
	return &memEnv{memModel: m, t: t, h: h}
}

func (e *memEnv) call(method, path, body string, want int) string {
	e.t.Helper()
	rec := do(e.t, e.h, method, path, "owner-t", body)
	if rec.Code != want {
		e.t.Fatalf("%s %s: %d %s (want %d)", method, path, rec.Code, rec.Body, want)
	}
	return rec.Body.String()
}

func (e *memEnv) service(project, name string) compile.Service {
	e.t.Helper()
	s, ok := findService(e.snap, project, name)
	if !ok {
		e.t.Fatalf("no service %s/%s", project, name)
	}
	return *s
}
