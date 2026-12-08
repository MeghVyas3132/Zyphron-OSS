//go:build integration

package backup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/testutil"
)

type env struct {
	ctx    context.Context
	d      *runtime.Docker
	pg     string
	target Target
}

func setup(t *testing.T, password string) env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	d, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	_, pg := testutil.StartPostgres(t)
	var out bytes.Buffer
	if code, err := d.Exec(ctx, pg, []string{"psql", "-U", "zyphron", "-d", "zyphron", "-v", "ON_ERROR_STOP=1", "-c",
		"create table schema_migrations(version int primary key); insert into schema_migrations values (1),(2);"},
		nil, &out, &out); err != nil || code != 0 {
		t.Fatalf("seed: code=%d err=%v %s", code, err, out.String())
	}
	dir := t.TempDir()
	return env{ctx: ctx, d: d, pg: pg, target: target(t, dir, password)}
}

func target(t *testing.T, dir, password string) Target {
	t.Helper()
	pw := filepath.Join(dir, "password-"+password)
	if err := os.WriteFile(pw, []byte(password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(dir, "repo")
	return Target{Repo: repo, PasswordFile: pw, User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())}
}

func TestBackupAndRestoreTest(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatalf("init: %v", err)
	}
	src := Sources{PostgresContainer: e.pg, DBName: "zyphron", DBUser: "zyphron"}
	wantFiles := goruntime.GOOS == "linux"
	if wantFiles {
		// Only on Linux (the supported host): Docker Desktop's macOS file sharing returns
		// EIO when restic opens a shared file with O_NOATIME.
		files := t.TempDir()
		if err := os.WriteFile(filepath.Join(files, "Caddyfile"), []byte("example"), 0o600); err != nil {
			t.Fatal(err)
		}
		src.Paths = []string{files}
	}
	id, err := Run(e.ctx, e.d, e.target, src)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if len(id) < 8 {
		t.Fatalf("snapshot id %q", id)
	}
	snaps, err := Snapshots(e.ctx, e.d, e.target)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	for _, s := range snaps {
		for _, tg := range s.Tags {
			tags[tg] = true
		}
	}
	if !tags[TagDatabase] || (wantFiles && !tags[TagFiles]) {
		t.Fatalf("snapshots %+v lack database and files tags", snaps)
	}
	if err := RestoreTest(e.ctx, e.d, e.target, nil); err != nil {
		t.Fatalf("restore test: %v", err)
	}
}

func TestRestoreTestFailsOnEmptyRepo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	d, err := runtime.NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	tg := target(t, t.TempDir(), "pw")
	if err := Init(ctx, d, tg); err != nil {
		t.Fatal(err)
	}
	if err := RestoreTest(ctx, d, tg, nil); err == nil {
		t.Fatal("restore test passed on an empty repository")
	}
}

func TestBackupFailsWithWrongPassword(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	wrong := e.target
	wrong.PasswordFile = target(t, filepath.Dir(e.target.Repo), "wrong").PasswordFile
	_, err := Run(e.ctx, e.d, wrong, Sources{PostgresContainer: e.pg, DBName: "zyphron", DBUser: "zyphron"})
	if err == nil || !strings.Contains(err.Error(), "restic") {
		t.Fatalf("want a restic error, got %v", err)
	}
	if snaps, err := Snapshots(e.ctx, e.d, e.target); err != nil || len(snaps) != 0 {
		t.Fatalf("snapshots after failed backup: %d err=%v", len(snaps), err)
	}
}

func TestBackupFailsWhenDumpFails(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	_, err := Run(e.ctx, e.d, e.target, Sources{PostgresContainer: e.pg, DBName: "no_such_db", DBUser: "zyphron"})
	if err == nil || !strings.Contains(err.Error(), "pg_dump") {
		t.Fatalf("want a pg_dump error, got %v", err)
	}
	if snaps, err := Snapshots(e.ctx, e.d, e.target); err != nil || len(snaps) != 0 {
		t.Fatalf("a partial dump was kept as a snapshot: %d err=%v", len(snaps), err)
	}
}

// An adopted app database is backed up next to Zyphron's own, under its own
// tag, and restore-tested on its own (it has no schema_migrations). A failing
// one does not stop the others.
func TestBackupAdoptedDatabase(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	_, app := testutil.StartPostgres(t)
	var out bytes.Buffer
	if code, err := e.d.Exec(e.ctx, app, []string{"psql", "-U", "zyphron", "-d", "zyphron", "-v", "ON_ERROR_STOP=1", "-c",
		"create table orders(id int primary key); insert into orders values (1);"}, nil, &out, &out); err != nil || code != 0 {
		t.Fatalf("seed: code=%d err=%v %s", code, err, out.String())
	}
	src := Sources{PostgresContainer: e.pg, DBName: "zyphron", DBUser: "zyphron",
		Databases: []Database{{Name: "shop", Container: app, DB: "zyphron", User: "zyphron"}}}
	if _, err := Run(e.ctx, e.d, e.target, src); err != nil {
		t.Fatalf("backup: %v", err)
	}
	snaps, err := Snapshots(e.ctx, e.d, e.target)
	if err != nil {
		t.Fatal(err)
	}
	tags := map[string]bool{}
	for _, s := range snaps {
		for _, tg := range s.Tags {
			tags[tg] = true
		}
	}
	if !tags[TagDatabase] || !tags[TagDatabase+"-shop"] {
		t.Fatalf("snapshots %+v", snaps)
	}
	if err := RestoreTest(e.ctx, e.d, e.target, src.Databases); err != nil {
		t.Fatalf("restore test: %v", err)
	}

	// One database gone: the others are still backed up, and the error names it.
	broken := src
	broken.Databases = []Database{{Name: "gone", Container: "zy-no-such-container", DB: "x", User: "x"}, src.Databases[0]}
	before := len(snaps)
	_, err = Run(e.ctx, e.d, e.target, broken)
	if err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("want an error naming the failed database, got %v", err)
	}
	if snaps, _ := Snapshots(e.ctx, e.d, e.target); len(snaps) != before+2 {
		t.Fatalf("snapshots after a partial failure: %d, want %d", len(snaps), before+2)
	}
	// Its restore test fails: it has no snapshot.
	if err := RestoreTest(e.ctx, e.d, e.target, broken.Databases); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("restore test of a database never backed up: %v", err)
	}
}
