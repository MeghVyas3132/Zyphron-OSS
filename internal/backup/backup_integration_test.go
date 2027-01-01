//go:build integration

package backup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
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
	t.Parallel()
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

func psql(t *testing.T, e env, container, db, sql string) string {
	t.Helper()
	var out, errb bytes.Buffer
	if code, err := e.d.Exec(e.ctx, container, []string{"psql", "-U", "zyphron", "-d", db, "-v", "ON_ERROR_STOP=1", "-tAc", sql}, nil, &out, &errb); err != nil || code != 0 {
		t.Fatalf("psql %s: code=%d err=%v %s", sql, code, err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

// Zyphron's own database failing must not cost the apps their backups.
func TestZyphronDumpFailureKeepsTheOthers(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	src := Sources{PostgresContainer: "zy-no-such-container", DBName: "zyphron", DBUser: "zyphron",
		Databases: []Database{{Name: "shop", Container: e.pg, DB: "zyphron", User: "zyphron"}}}
	if _, err := Run(e.ctx, e.d, e.target, src); err == nil || !strings.Contains(err.Error(), "zyphron") {
		t.Fatalf("the failure is not reported: %v", err)
	}
	snaps, err := Snapshots(e.ctx, e.d, e.target)
	if err != nil || len(snaps) != 1 || snaps[0].Tags[0] != TagDatabase+"-shop" {
		t.Fatalf("snapshots %+v %v", snaps, err)
	}
}

// Restores go to a new or empty database, never over data; one that fails
// part-way leaves nothing behind.
func TestRestoreDatabase(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	psql(t, e, e.pg, "zyphron", "create table notes(body text); insert into notes values ('first')")
	src := Sources{PostgresContainer: e.pg, DBName: "zyphron", DBUser: "zyphron"}
	first, err := Run(e.ctx, e.d, e.target, src)
	if err != nil {
		t.Fatal(err)
	}
	psql(t, e, e.pg, "zyphron", "update notes set body = 'second'")
	if _, err := Run(e.ctx, e.d, e.target, src); err != nil {
		t.Fatal(err)
	}
	restore := func(snapshot, into string) error {
		_, err := RestoreDatabase(e.ctx, e.d, e.target, src, Restore{Name: "zyphron", Snapshot: snapshot, Into: into})
		return err
	}
	if err := restore("", "back"); err != nil {
		t.Fatal(err)
	}
	if got := psql(t, e, e.pg, "back", "select body from notes"); got != "second" {
		t.Fatalf("latest: %q", got)
	}
	if err := restore(first, "older"); err != nil {
		t.Fatal(err)
	}
	if got := psql(t, e, e.pg, "older", "select body from notes"); got != "first" {
		t.Fatalf("a chosen snapshot: %q", got)
	}
	// Never over data.
	psql(t, e, e.pg, "zyphron", "update notes set body = 'live'")
	if err := restore("", "zyphron"); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("restored over a live database: %v", err)
	}
	if got := psql(t, e, e.pg, "zyphron", "select body from notes"); got != "live" {
		t.Fatalf("the live database changed: %q", got)
	}
	// Into a database that exists and is empty (a rebuilt server).
	psql(t, e, e.pg, "zyphron", "create database fresh")
	if err := restore("", "fresh"); err != nil {
		t.Fatal(err)
	}
	if err := restore("deadbeef", "nope"); err == nil {
		t.Fatal("an unknown snapshot was accepted")
	}
	for _, bad := range []string{"-x", "a b", "a;b"} {
		if err := restore("", bad); err == nil {
			t.Fatalf("database name %q accepted", bad)
		}
	}
	if got := psql(t, e, e.pg, "zyphron", "select count(*) from pg_database where datname = 'nope'"); got != "0" {
		t.Fatal("a failed restore left a database behind")
	}
}

// ownedTempDir is a temporary directory a restore may fill with root's files:
// they are handed to the test's user before Go deletes it.
func ownedTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
		if out, err := exec.Command("docker", "run", "--rm", "-v", dir+":/d", "postgres:17-alpine", "chown", "-R", owner, "/d").CombinedOutput(); err != nil {
			t.Errorf("hand %s over: %v %s", dir, err, out)
		}
	})
	return dir
}

// Named volumes are backed up and restored; a missing one is an error, not an
// empty snapshot. Old snapshots go, per source.
func TestVolumesAndRetention(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	vol := fmt.Sprintf("zy-backup-%d", time.Now().UnixNano())
	root := e.target
	root.User = ""
	id, err := e.d.StartJob(e.ctx, vol, runtime.Job{Image: "postgres:17-alpine", Binds: []string{vol + ":/v"},
		Cmd: []string{"sh", "-c", "echo object > /v/file && sleep 300"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = e.d.Remove(context.Background(), id)
		_ = exec.Command("docker", "volume", "rm", vol).Run()
	})
	src := Sources{PostgresContainer: e.pg, DBName: "zyphron", DBUser: "zyphron", Volumes: []string{vol}}
	for range 3 {
		if _, err := Run(e.ctx, e.d, root, src); err != nil {
			t.Fatal(err)
		}
	}
	byPath := src // a host path: the volume's own directory
	out, err := exec.Command("docker", "volume", "inspect", "-f", "{{.Mountpoint}}", vol).Output()
	if err != nil {
		t.Fatal(err)
	}
	byPath.Volumes, byPath.Paths = nil, []string{strings.TrimSpace(string(out))}
	if _, err := Run(e.ctx, e.d, root, byPath); err != nil {
		t.Fatalf("host path: %v", err)
	}
	pathDir := filepath.Join(ownedTempDir(t), "p")
	if err := RestoreFiles(e.ctx, e.d, root, "", pathDir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(pathDir, "src", byPath.Paths[0], "file")); err != nil || string(b) != "object\n" {
		t.Fatalf("restored path %q %v", b, err)
	}
	if _, err := Run(e.ctx, e.d, root, src); err != nil { // the volume again, as the latest
		t.Fatal(err)
	}
	missing := src
	missing.Volumes = []string{vol + "-typo"}
	if _, err := Run(e.ctx, e.d, root, missing); err == nil || !strings.Contains(err.Error(), "typo") {
		t.Fatalf("a missing volume: %v", err)
	}
	missing.Volumes, missing.Paths = nil, []string{"/zy-no-such-path"}
	if _, err := Run(e.ctx, e.d, root, missing); err == nil {
		t.Fatal("a missing path was backed up as empty")
	}
	if err := Forget(e.ctx, e.d, root, src, Keep{Daily: 1}); err != nil {
		t.Fatal(err)
	}
	snaps, err := Snapshots(e.ctx, e.d, root)
	if err != nil || len(snaps) != 2 { // one database, one files
		t.Fatalf("after retention: %d snapshots %+v %v", len(snaps), snaps, err)
	}
	dir := filepath.Join(ownedTempDir(t), "out")
	if err := RestoreFiles(e.ctx, e.d, root, "", dir); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "volumes", vol, "file")); err != nil || string(b) != "object\n" {
		t.Fatalf("restored %q %v", b, err)
	}
	if err := RestoreFiles(e.ctx, e.d, root, "", dir); err == nil {
		t.Fatal("restored over existing files")
	}
}

// A backup restored on another server still says who owns and may use what: an
// API that logs in as a role with grants (Supabase's, PostgREST) needs both.
func TestRestoreKeepsOwnersAndPrivileges(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	psql(t, e, e.pg, "zyphron", `create role "api user" login noinherit; create role anon; grant anon to "api user"; create role keeper bypassrls;
		create table notes(body text); alter table notes owner to keeper; alter table notes enable row level security; grant select on notes to anon`)
	src := Sources{PostgresContainer: e.pg, DBName: "zyphron", DBUser: "zyphron"}
	if _, err := Run(e.ctx, e.d, e.target, src); err != nil {
		t.Fatal(err)
	}
	_, other := testutil.StartPostgres(t)
	psql(t, e, other, "zyphron", `create role keeper login`) // exists: stays as it is
	if _, err := RestoreDatabase(e.ctx, e.d, e.target, src, Restore{Name: "zyphron", Container: other, Into: "back"}); err != nil {
		t.Fatal(err)
	}
	for sql, want := range map[string]string{
		"select tableowner || rowsecurity from pg_tables where tablename = 'notes'":                                            "keepertrue",
		"select has_table_privilege('anon', 'notes', 'select')":                                                                "t",
		"select pg_has_role('api user', 'anon', 'member')":                                                                     "t",
		"select string_agg(concat_ws(' ', rolname, rolcanlogin, rolinherit), ',') from pg_roles where rolname in ('api user')": "api user t f",
		"select concat_ws(' ', rolcanlogin, rolbypassrls) from pg_roles where rolname = 'keeper'":                              "t f",
		"set role anon; select count(*) from notes":                                                                            "SET\n0",
	} {
		if got := psql(t, e, other, "back", sql); got != want {
			t.Errorf("%s: %q, want %q", sql, got, want)
		}
	}
}

// A clock that was ahead for a while leaves a backup dated in the future.
// Retention must not take it for the day's latest and remove the new ones.
func TestABackupDatedAheadDoesNotCostTheNewOnes(t *testing.T) {
	e := setup(t, "right")
	if err := Init(e.ctx, e.d, e.target); err != nil {
		t.Fatal(err)
	}
	src := Sources{PostgresContainer: e.pg, DBName: "zyphron", DBUser: "zyphron"}
	keep := Keep{Daily: 1}
	old, err := Run(e.ctx, e.d, e.target, src)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Minute).UTC().Format("2006-01-02 15:04:05")
	if _, err := restic(e.ctx, e.d, e.target, nil, "rewrite", "--forget", "--new-time", at, old); err != nil {
		t.Fatal(err)
	}
	id, err := Run(e.ctx, e.d, e.target, src)
	if err != nil {
		t.Fatal(err)
	}
	if err := Forget(e.ctx, e.d, e.target, src, keep); err != nil {
		t.Fatal(err)
	}
	if got, err := pick(e.ctx, e.d, e.target, TagDatabase, ""); err != nil || got != id {
		t.Fatalf("the latest is %.8s, want the new one %.8s: %v", got, id, err)
	}
	if snaps, err := Snapshots(e.ctx, e.d, e.target); err != nil || len(snaps) != 2 {
		t.Fatalf("%+v %v", snaps, err)
	}
}
