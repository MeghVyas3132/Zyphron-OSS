package backup

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// fakeExec plays Docker for the backup steps.
type fakeExec struct {
	mu       sync.Mutex
	have     map[string]bool
	pulled   []string
	jobs     [][]string
	jobCtxOK []bool // whether each job's context was still live
	started  []runtime.Job
	cancel   context.CancelFunc // called when pg_dump runs
	running  chan struct{}      // closed once the backup job reads the dump
}

func (f *fakeExec) HasImage(_ context.Context, image string) (bool, error) { return f.have[image], nil }

func (f *fakeExec) Pull(_ context.Context, image string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulled = append(f.pulled, image)
	return nil
}

func (f *fakeExec) Exec(ctx context.Context, _ string, cmd []string, stdin io.Reader, stdout, _ io.Writer) (int, error) {
	if cmd[0] == "pg_dump" {
		_, _ = io.WriteString(stdout, "create table t();\n")
		<-f.running
		f.cancel() // the backup is cancelled mid-dump
		return -1, context.Canceled
	}
	if stdin != nil {
		_, _ = io.Copy(io.Discard, stdin)
	}
	return 0, nil
}

func (f *fakeExec) RunJob(ctx context.Context, j runtime.Job, stdin io.Reader, stdout, _ io.Writer) (int, error) {
	f.mu.Lock()
	f.jobs = append(f.jobs, j.Cmd)
	f.jobCtxOK = append(f.jobCtxOK, ctx.Err() == nil)
	f.mu.Unlock()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if slices.Contains(j.Cmd, "backup") {
		close(f.running)
	}
	if stdin != nil {
		_, _ = io.Copy(io.Discard, stdin)
	}
	if slices.Contains(j.Cmd, "backup") {
		_, _ = io.WriteString(stdout, `{"message_type":"summary","snapshot_id":"partial1"}`+"\n")
	}
	return 0, nil
}

func (f *fakeExec) StartJob(_ context.Context, _ string, j runtime.Job) (string, error) {
	f.started = append(f.started, j)
	return "", errors.New("stop here")
}

func (f *fakeExec) Remove(context.Context, string) error { return nil }

// A backup cancelled mid-dump still forgets the partial snapshot restic made.
func TestCancelledBackupForgetsPartialSnapshot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeExec{have: map[string]bool{ResticImage: true}, cancel: cancel, running: make(chan struct{})}
	_, err := Run(ctx, f, Target{Repo: "/r", PasswordFile: "/p"}, Sources{PostgresContainer: "pg", DBName: "d", DBUser: "u"})
	if err == nil {
		t.Fatal("cancelled backup succeeded")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, cmd := range f.jobs {
		if slices.Contains(cmd, "forget") {
			if !f.jobCtxOK[i] || !strings.Contains(strings.Join(cmd, " "), "partial1") {
				t.Fatalf("forget %v ran with a cancelled context", cmd)
			}
			return
		}
	}
	t.Fatalf("partial snapshot not forgotten: jobs %v", f.jobs)
}

// Images already present are not pulled again; the throwaway restore-test
// Postgres has a memory limit.
func TestPresentImagesNotPulledAndRestoreDBLimited(t *testing.T) {
	f := &fakeExec{have: map[string]bool{"postgres:17-alpine": true}}
	_ = restoreInto(context.Background(), f, Target{Repo: "/r", PasswordFile: "/p"}, zyphronSource(Sources{}))
	if len(f.pulled) != 0 {
		t.Fatalf("pulled %v", f.pulled)
	}
	// It holds a copy of everything, open to whoever reaches it.
	if len(f.started) != 1 || f.started[0].MemoryMB <= 0 || f.started[0].Network != "none" {
		t.Fatalf("restore-test postgres %+v", f.started)
	}
}

// dumpExec plays a restore whose dump ends with code.
type dumpExec struct {
	fakeExec
	code int
	dump string
	fed  string
}

func (f *dumpExec) RunJob(_ context.Context, _ runtime.Job, _ io.Reader, stdout, _ io.Writer) (int, error) {
	_, err := io.WriteString(stdout, "create table t();\n"+f.dump)
	return f.code, err
}

func (f *dumpExec) Exec(_ context.Context, _ string, _ []string, stdin io.Reader, _, _ io.Writer) (int, error) {
	b, err := io.ReadAll(stdin)
	f.fed = string(b)
	return 0, err
}

// A dump cut short is never committed: it would pass for a complete restore.
func TestLoadCommitsOnlyACompleteDump(t *testing.T) {
	const end = "--\n-- PostgreSQL database dump complete\n--\n\n\\unrestrict abc\n\n"
	ok := &dumpExec{dump: end}
	if err := load(context.Background(), ok, Target{}, dbSource{}, "s", "pg", "u", "d"); err != nil || !strings.HasSuffix(ok.fed, "commit;\n") {
		t.Fatalf("complete dump: %v %q", err, ok.fed)
	}
	// The second is one that restic knows nothing about: the agent died while it
	// was made, and restic saved what it had.
	for _, cut := range []*dumpExec{{code: 1, dump: end}, {}} {
		if err := load(context.Background(), cut, Target{}, dbSource{}, "s", "pg", "u", "d"); err == nil || strings.Contains(cut.fed, "commit") {
			t.Fatalf("dump cut short: %v %q", err, cut.fed)
		}
	}
}

// refuses is a restic that ends before it reads anything.
type refuses struct{ fakeExec }

func (*refuses) Exec(_ context.Context, _ string, cmd []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
	if cmd[0] == "psql" {
		_, _ = io.WriteString(stdout, "do $zyphron$ begin end $zyphron$;")
		return 0, nil
	}
	_, err := io.WriteString(stdout, "create table t();\n")
	return -1, err
}

func (*refuses) RunJob(_ context.Context, _ runtime.Job, _ io.Reader, _, stderr io.Writer) (int, error) {
	_, err := io.WriteString(stderr, "Fatal: wrong password or no key found\n")
	return 12, err
}

func TestTheStorageSaysWhyItRefuses(t *testing.T) {
	_, err := backupDatabase(t.Context(), &refuses{}, Target{Repo: "/r"}, dbSource{db: "d"})
	if err == nil || !strings.Contains(err.Error(), "wrong password") || strings.Contains(err.Error(), "pipe") {
		t.Fatal(err)
	}
}

func TestRestoredName(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for db, want := range map[string]string{
		"shop":                  "shop_restored_20260102_030405",
		"My-Shop.v2":            "my_shop_v2_restored_20260102_030405",
		"2nd":                   "_2nd_restored_20260102_030405",
		"café":                  "caf__restored_20260102_030405",
		strings.Repeat("a", 63): strings.Repeat("a", 38) + "_restored_20260102_030405",
	} {
		if got := restoredName(db, at); got != want || !pgName.MatchString(got) {
			t.Errorf("%s: %s", db, got)
		}
	}
}

type leftovers struct {
	machine
	down    bool
	removed []string
}

func (l *leftovers) List(ctx context.Context) ([]runtime.Observed, error) {
	if l.down {
		return nil, errors.New("Docker is not up yet")
	}
	return l.machine.List(ctx)
}

func (l *leftovers) Remove(_ context.Context, id string) error {
	l.removed = append(l.removed, id)
	return nil
}

func TestLeftoverRestoreTestsAreRemoved(t *testing.T) {
	job := map[string]string{runtime.LabelJob: "true"}
	l := &leftovers{down: true, machine: machine{list: []runtime.Observed{{ID: "1", Name: "zyphron-restore-test-abc", Labels: job, Running: true},
		{ID: "2", Name: "zyphron-restore-test-of-the-owner"}, {ID: "3", Name: "backup", Labels: job}}}}
	s := &Scheduler{ConfigPath: t.TempDir() + "/none.yaml", StatePath: t.TempDir() + "/s.json", Docker: l}
	s.Tick(t.Context())
	l.down = false
	s.Tick(t.Context())
	s.Tick(t.Context())
	if strings.Join(l.removed, " ") != "1" {
		t.Fatalf("removed %v", l.removed)
	}
}
