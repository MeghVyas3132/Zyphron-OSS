package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

func validPlan(rev int64) plan.Plan {
	return plan.Plan{
		Revision:   rev,
		Containers: []plan.Container{{Service: "web", Name: "web", Image: "traefik/whoami:v1.10"}},
		Routes:     []plan.Route{{Hosts: []string{"a.example.com"}, Upstreams: []plan.Upstream{{Service: "web", Port: 80, Weight: 1}}}},
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "plan.json")}
	if err := s.Save(validPlan(3)); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, ok, err := s.Load()
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if got.Revision != 3 || got.Containers[0].Image != "traefik/whoami:v1.10" {
		t.Fatalf("round trip mismatch: %+v", got)
	}
}

func TestLoadMissingReturnsFalse(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "plan.json")}
	_, ok, err := s.Load()
	if err != nil || ok {
		t.Fatalf("missing file: ok=%v err=%v, want false,nil", ok, err)
	}
}

func TestLoadCorruptKeepsNothingApplied(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(`{"revision": 3, "contain`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ok, err := Store{Path: path}.Load()
	if err == nil || ok {
		t.Fatalf("corrupt file: ok=%v err=%v, want false and an error", ok, err)
	}
}

func TestLoadRejectsInvalidPlanOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(`{"revision":1,"containers":[{"service":"web","name":"web","image":""}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := (Store{Path: path}).Load(); err == nil || ok {
		t.Fatalf("invalid plan on disk: ok=%v err=%v", ok, err)
	}
}

func TestSaveIsAtomic(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "plan.json")}
	if err := s.Save(validPlan(1)); err != nil {
		t.Fatal(err)
	}
	bad := validPlan(2)
	bad.Containers[0].Image = ""
	if err := s.Save(bad); err == nil {
		t.Fatal("saving an invalid plan succeeded")
	}
	got, ok, err := s.Load()
	if err != nil || !ok || got.Revision != 1 {
		t.Fatalf("after failed save: rev=%d ok=%v err=%v, want rev 1", got.Revision, ok, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(s.Path))
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %d entries", len(entries))
	}
}

func TestSaveRejectsLowerRevision(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "plan.json")}
	if err := s.Save(validPlan(5)); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(validPlan(2)); err == nil {
		t.Fatal("saving a lower revision succeeded")
	}
}

func TestSaveCreatesParentDirectory(t *testing.T) {
	s := Store{Path: filepath.Join(t.TempDir(), "nested", "agent", "plan.json")}
	if err := s.Save(validPlan(1)); err != nil {
		t.Fatalf("save into missing dir: %v", err)
	}
}
