package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

//nolint:gosec // made-up credentials: the answer must hide them
const withShop = `target: {repo: "rest:https://me:hunter2@backup.example/zy", password_file: /x}
sources: {postgres_container: pg, db_name: d, db_user: u, paths: [], volumes: [uploads], databases: [{name: shop, container: c, db: shop, user: u}]}
`

func TestAsk(t *testing.T) {
	s := newSched(t, withShop)
	var restored []Restore
	var restoreErr error
	s.restoreDB = func(_ context.Context, _ Config, r Restore) (string, error) {
		restored = append(restored, r)
		return "shop_restored_1", restoreErr
	}
	lists := 0
	s.list = func(context.Context, Config) ([]Snapshot, error) {
		lists++
		return []Snapshot{{Host: backupHost, Short: "aaaaaaaa", Time: "2026-12-25T03:00:00.123456789+01:00", Tags: []string{"zyphron-db"}},
			{Short: "bbbbbbbb", Time: "2026-12-25T03:01:00Z", Tags: []string{"zyphron-db-shop"}},
			{Short: "cccccccc", Time: "2026-12-25T03:02:00Z", Tags: []string{"zyphron-files"}},
			{Short: "dddddddd", Time: "2026-12-25T03:03:00Z", Tags: []string{"someone-else"}}}, nil
	}
	ask := func(q plan.BackupAsk) (plan.BackupStatus, string) {
		t.Helper()
		st, err := s.Ask(t.Context(), q)
		if err != nil {
			return st, err.Error()
		}
		return st, ""
	}
	if _, err := ask(plan.BackupAsk{Start: plan.BackupTest}); !strings.Contains(err, "no backup to test") {
		t.Fatalf("test before any backup: %q", err)
	}
	s.at(0)
	lists = 0 // the first backup looked whose backups are there
	st, _ := ask(plan.BackupAsk{})
	if !st.Set || st.Where != "rest:https://backup.example/zy" || strings.Join(st.Databases, " ") != "zyphron shop" || strings.Join(st.Files, " ") != "uploads" || st.Backup.OK != s.now {
		t.Fatalf("%+v", st)
	}
	if len(st.Snapshots) != 3 || st.Snapshots[0].Database != "" || st.Snapshots[1].Database != "shop" || st.Snapshots[2].Database != "zyphron" {
		t.Fatalf("newest first, and only ours: %+v", st.Snapshots)
	}
	if ask(plan.BackupAsk{}); lists != 1 {
		t.Fatalf("listed %d times in a row", lists)
	}

	for want, q := range map[string]plan.BackupAsk{
		"no database":    {Start: plan.BackupRestore, Database: "nope"},
		"not a snapshot": {Start: plan.BackupRestore, Database: "shop", Snapshot: "--help"},
		"cannot start":   {Start: "forget"},
	} {
		if _, err := ask(q); !strings.Contains(err, want) {
			t.Errorf("%+v: %q, want %q", q, err, want)
		}
	}

	runs, tests := s.runs, s.tests
	if st, err := ask(plan.BackupAsk{Start: plan.BackupRun}); err != "" || st.Queued != plan.BackupRun {
		t.Fatalf("%+v %q", st, err)
	}
	if _, err := ask(plan.BackupAsk{Start: plan.BackupTest}); err != "a backup is about to start; ask again when it is done" {
		t.Fatal(err)
	}
	s.at(time.Second)
	ask(plan.BackupAsk{Start: plan.BackupTest})
	s.at(time.Second)
	s.at(time.Second)
	if s.runs != runs+1 || s.tests != tests+1 {
		t.Fatalf("%d more backups, %d more tests, want one each", s.runs-runs, s.tests-tests)
	}

	s.evs = nil
	ask(plan.BackupAsk{Start: plan.BackupRestore, Database: "shop", Snapshot: "bbbbbbbb"})
	s.at(time.Second)
	restoreErr = errors.New("disk full")
	ask(plan.BackupAsk{Start: plan.BackupRestore, Database: "shop"})
	s.at(time.Second)
	if len(restored) != 2 || restored[0] != (Restore{Name: "shop", Snapshot: "bbbbbbbb"}) || s.kinds() != "restore.done restore.failed" {
		t.Fatalf("%+v, %s", restored, s.kinds())
	}
	if !strings.Contains(s.evs[0].Message, "shop_restored_1") || !strings.Contains(s.evs[1].Message, "disk full") {
		t.Fatalf("%+v", s.evs)
	}
}

func TestAskWithoutSettings(t *testing.T) {
	s := &Scheduler{ConfigPath: t.TempDir() + "/none.yaml"}
	if st, err := s.Ask(t.Context(), plan.BackupAsk{}); err != nil || st.Set {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := s.Ask(t.Context(), plan.BackupAsk{Start: plan.BackupRun}); err == nil {
		t.Fatal("started without settings")
	}
	broken := newSched(t, "targett: {}\n")
	if st, err := broken.Ask(t.Context(), plan.BackupAsk{}); err != nil || !st.Set || st.Problem == "" {
		t.Fatalf("%+v %v", st, err)
	}
}

// The loop wakes for a request, and a page that follows it sees it run.
func TestAskWakesTheLoop(t *testing.T) {
	started, finish := make(chan struct{}, 9), make(chan struct{})
	var mu sync.Mutex
	runs := 0
	s := &Scheduler{ConfigPath: writeConfig(t, minimal+"schedule: \"off\"\ntest_schedule: \"off\"\n"), StatePath: t.TempDir() + "/s.json",
		Put: func([]release.Event) error { return nil },
		backup: func(context.Context, Config) error {
			mu.Lock()
			runs++
			mu.Unlock()
			started <- struct{}{}
			<-finish
			return nil
		},
		list: func(context.Context, Config) ([]Snapshot, error) { return nil, nil }}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.Loop(ctx) }()
	if _, err := s.Ask(ctx, plan.BackupAsk{Start: plan.BackupRun}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not wake")
	}
	if st, err := s.Ask(ctx, plan.BackupAsk{}); err != nil || st.Running != plan.BackupRun {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := s.Ask(ctx, plan.BackupAsk{Start: plan.BackupRun}); err == nil || !strings.Contains(err.Error(), "is running") {
		t.Fatalf("a second one: %v", err)
	}
	close(finish)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if st, _ := s.Ask(ctx, plan.BackupAsk{}); st.Running == "" && !st.Backup.OK.IsZero() {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("%+v", st)
		}
	}
	cancel()
	<-done
	if runs != 1 {
		t.Fatalf("%d backups", runs)
	}
}

// machine is a Docker with containers to look through.
type machine struct {
	runtime.Execer // not used
	list           []runtime.Observed
	env            map[string][]string
	mnt            map[string][]string
	dbs            map[string]map[string]int // databases of a container, and their tables
}

// Exec answers psql in the containers of dbs.
func (m machine) Exec(_ context.Context, id string, cmd []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
	dbs, ok := m.dbs[id]
	if !ok {
		return -1, errors.New("no psql here")
	}
	sql, conn := cmd[len(cmd)-1], cmd[slices.Index(cmd, "-d")+1]
	if strings.Contains(sql, "pg_database") {
		_, err := io.WriteString(stdout, strings.Join(slices.Sorted(maps.Keys(dbs)), "\n")+"\n")
		return 0, err
	}
	_, name, _ := strings.Cut(conn, "dbname='")
	_, err := fmt.Fprintln(stdout, dbs[strings.ReplaceAll(strings.TrimSuffix(name, "'"), `\'`, "'")])
	return 0, err
}

func (m machine) Pull(context.Context, string) error               { return nil }
func (m machine) List(context.Context) ([]runtime.Observed, error) { return m.list, nil }
func (m machine) Inspect(_ context.Context, id string) (runtime.Inspected, error) {
	return runtime.Inspected{Env: m.env[id], Mounts: m.mnt[id]}, nil
}

func newMachine() machine {
	m := machine{env: map[string][]string{}, mnt: map[string][]string{
		"web": {"/srv/uploads:/app/uploads", "/srv/conf:/conf:ro", "/var/run/docker.sock:/s", "/:/host", "shop_files:/files", "plain_data:/peek",
			"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef:/anon"},
		"plain": {"plain_data:/var/lib/postgresql/data"},
	}}
	add := func(name, image string, labels map[string]string, running bool, env ...string) {
		m.list = append(m.list, runtime.Observed{ID: name, Name: name, Image: image, Labels: labels, Running: running})
		m.env[name] = append(env, "PGDATA=/var/lib/postgresql/data", "PG_MAJOR=17")
	}
	managed := func(kind, service string) map[string]string {
		return map[string]string{runtime.LabelManaged: "true", kind: "true", runtime.LabelService: service}
	}
	add("shop_db.1", "postgres:16", nil, true, "POSTGRES_USER=shop", "POSTGRES_DB=orders")
	add("supa-db", "public.ecr.aws/supabase/postgres:17", nil, true, "POSTGRES_DB=x")
	add("plain", "postgres:17", nil, true)
	add("stopped", "postgres:17", nil, false)
	add("zyphron-postgres-ab12", "postgres:17", managed(runtime.LabelSystem, "zyphron-postgres"), true)
	add("test-restore", "postgres:17", map[string]string{runtime.LabelJob: "true"}, true)
	add("blog-db-r7-1", "postgres:17", managed("x", "blog-db"), true, "POSTGRES_PASSWORD=x")
	add("blog-db-r6-1", "postgres:17", managed("x", "blog-db"), true, "POSTGRES_PASSWORD=x")
	m.list = append(m.list, runtime.Observed{ID: "web", Name: "web", Image: "nginx", Running: true})
	m.env["web"] = []string{"POSTGRES_USER=shop", "DATABASE_URL=postgres://db"} // a client, not a database
	return m
}

func TestFound(t *testing.T) {
	s := &Scheduler{Docker: newMachine()}
	s.defaults()
	want := []Database{
		{Name: "blog-db", Container: "blog-db", DB: "postgres", User: "postgres", RestoreImage: "postgres:17"},
		{Name: "plain", Container: "plain", DB: "postgres", User: "postgres", RestoreImage: "postgres:17"},
		{Name: "shop-db-1", Container: "shop_db.1", DB: "orders", User: "shop", RestoreImage: "postgres:16"},
		{Name: "supa-db", Container: "supa-db", DB: "postgres", User: "supabase_admin", RestoreImage: "public.ecr.aws/supabase/postgres:17"},
	}
	got, files := s.found(t.Context(), Config{})
	if !slices.Equal(got, want) || strings.Join(files, " ") != "/srv/uploads shop_files" {
		t.Fatalf("got  %+v %v\nwant %+v", got, files, want)
	}
	if got, files := s.found(t.Context(), Config{Sources: Sources{Databases: want[1:], Paths: []string{"/srv"}}}); len(got) != 1 || got[0].Name != "blog-db" || len(files) != 1 {
		t.Fatalf("%+v", got)
	}
	// A name in use for another container is not taken twice.
	if got, _ := s.found(t.Context(), Config{Sources: Sources{Databases: []Database{{Name: "plain", Container: "other"}}}}); got[1].Name != "plain-2" {
		t.Fatalf("%+v", got)
	}
}

func TestSetup(t *testing.T) {
	dir := t.TempDir()
	runs := 0
	var createErr error
	var evs []release.Event
	m := newMachine()
	m.list = m.list[:2]
	s := &Scheduler{ConfigPath: dir + "/none.yaml", ManagedPath: dir + "/agent/backup.yaml", StatePath: dir + "/agent/backup.json", Docker: m,
		Put:    func(e []release.Event) error { evs = append(evs, e...); return nil },
		backup: func(context.Context, Config) error { runs++; return nil },
		test:   func(context.Context, Config) error { return nil },
		create: func(context.Context, Config) error { return createErr },
		list:   func(context.Context, Config) ([]Snapshot, error) { return nil, nil }}
	ask := func(q plan.BackupAsk) plan.BackupStatus {
		t.Helper()
		st, err := s.Ask(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	setup := func(where string) plan.BackupAsk {
		return plan.BackupAsk{Start: plan.BackupSetup, Setup: &plan.BackupSetupAsk{Where: where, KeyID: "key", Secret: "hunter2"}}
	}
	if st := ask(plan.BackupAsk{}); st.Set || strings.Join(st.Uncovered, " ") != "shop-db-1 supa-db" {
		t.Fatalf("%+v", st)
	}

	// The storage refuses: nothing is set up, and the page says why.
	createErr = errors.New("access denied")
	if st := ask(setup("https://s3.example.com/shop")); st.Queued != plan.BackupSetup {
		t.Fatalf("%+v", st)
	}
	s.Tick(t.Context())
	if st := ask(plan.BackupAsk{}); st.Set || !strings.Contains(st.Problem, "access denied") || st.Running != "" || runs != 0 {
		t.Fatalf("%+v, %d backups", st, runs)
	}
	first, _ := os.ReadFile(dir + "/agent/backup-password")

	createErr = nil
	ask(setup("https://s3.example.com/shop/"))
	s.Tick(t.Context())
	st := ask(plan.BackupAsk{})
	if !st.Set || !st.Managed || st.Problem != "" || runs != 1 || st.Backup.OK.IsZero() || st.Where != "s3:https://s3.example.com/shop" ||
		strings.Join(st.Databases, " ") != "zyphron shop-db-1 supa-db" || len(st.Uncovered) != 0 || st.Password != "" {
		t.Fatalf("%+v, %d backups", st, runs)
	}
	if p := ask(plan.BackupAsk{Start: plan.BackupPassword}).Password; len(p) < 20 || p+"\n" != string(first) {
		t.Fatalf("password %q, first %q", p, first)
	}
	for _, f := range []string{"backup.yaml", "backup-password"} {
		if i, err := os.Stat(dir + "/agent/" + f); err != nil || i.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", f, i, err)
		}
	}
	if _, err := s.Ask(t.Context(), setup("https://s3.example.com/other")); err == nil {
		t.Fatal("set up twice")
	}

	// The next setup, after the file was removed, starts a new record.
	if err := os.Remove(dir + "/agent/backup.yaml"); err != nil {
		t.Fatal(err)
	}
	ask(setup("https://s3.example.com/new"))
	s.Tick(t.Context())
	if runs != 2 {
		t.Fatalf("%d backups, want one to the new place too", runs)
	}

	// A database that came later is added with a click.
	s.Docker = newMachine()
	if st := ask(plan.BackupAsk{}); strings.Join(st.Uncovered, " ") != "blog-db plain /srv/uploads shop_files" {
		t.Fatalf("%+v", st)
	}
	if st := ask(plan.BackupAsk{Start: plan.BackupAdd, Database: "blog-db"}); !slices.Contains(st.Databases, "blog-db") || strings.Join(st.Uncovered, " ") != "plain /srv/uploads shop_files" {
		t.Fatalf("%+v", st)
	}
	if _, err := s.Ask(t.Context(), plan.BackupAsk{Start: plan.BackupAdd, Database: "nope"}); err == nil {
		t.Fatal("added a database that is not there")
	}
	if st := ask(plan.BackupAsk{Start: plan.BackupAdd, Database: "/srv/uploads"}); !slices.Contains(st.Files, "/srv/uploads") {
		t.Fatalf("%+v", st)
	}
	for _, x := range []string{"/srv/uploads", "blog-db"} {
		if st := ask(plan.BackupAsk{Start: plan.BackupDrop, Database: x}); !slices.Contains(st.Uncovered, x) || slices.Contains(st.Files, x) || slices.Contains(st.Databases, x) {
			t.Fatalf("%s: %+v", x, st)
		}
	}
	for _, x := range []string{"zyphron", "/etc/zyphron", "nope"} {
		if _, err := s.Ask(t.Context(), plan.BackupAsk{Start: plan.BackupDrop, Database: x}); err == nil {
			t.Fatalf("dropped %s", x)
		}
	}
	if len(evs) != 0 {
		t.Fatalf("%+v", evs)
	}
}

func TestSetupTarget(t *testing.T) {
	for where, want := range map[string]string{
		"https://s3.example.com/a/b/": "s3:https://s3.example.com/a/b",
		"/mnt/backups/":               "/mnt/backups",
		"/etc/zyphron/x":              "",
		"/etc":                        "",
		"/":                           "",
		"https://s3.example.com":      "",
		"https://me:pw@s3.example/b":  "",
		"ftp://x/y":                   "",
		"backups":                     "",
		"":                            "",
	} {
		got, err := setupTarget(plan.BackupSetupAsk{Where: where, KeyID: "k", Secret: "s"}, []string{"/etc/zyphron"})
		if got.Repo != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", where, got.Repo, err)
		}
	}
	if _, err := setupTarget(plan.BackupSetupAsk{Where: "https://s3.example.com/b"}, nil); err == nil {
		t.Error("a bucket without keys")
	}
}

// stuck is a Docker whose jobs say something and never end.
type stuck struct{ runtime.Execer }

func (stuck) Pull(context.Context, string) error { return nil }
func (stuck) RunJob(ctx context.Context, _ runtime.Job, _ io.Reader, _, stderr io.Writer) (int, error) {
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	_, _ = io.WriteString(stderr, "Stat(<config/>) returned error, retrying after 5.3s: Stat: Access Denied.\n")
	<-ctx.Done()
	return -1, ctx.Err()
}

func TestInitSaysWhatItWaitedFor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := Init(ctx, stuck{}, Target{Repo: "s3:http://x/y", PasswordFile: "/x"}); err == nil || !strings.Contains(err.Error(), "Access Denied") {
		t.Fatal(err)
	}
}

func TestLastLine(t *testing.T) {
	for in, want := range map[string]string{
		"a\nFatal: b\n": "Fatal: b",
		`{"message_type":"exit_error","code":10,"message":"Fatal: no repository\nIs there one?"}`: "Fatal: no repository",
	} {
		if got := lastLine(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// A Postgres often holds more databases than the one it was started with: an app
// that made its own must not look backed up when only an empty one is.
func TestFoundEveryDatabaseOfAServer(t *testing.T) {
	m := newMachine()
	m.dbs = map[string]map[string]int{
		"shop_db.1": {"orders": 3, "postgres": 0, "Stock's": 2},
		"plain":     {"postgres": 0, "made-later": 1},
		"supa-db":   {"postgres": 0},
	}
	s := &Scheduler{Docker: m}
	s.defaults()
	in := func(c Config) string {
		got, _ := s.found(t.Context(), c)
		var out []string
		for _, d := range got {
			out = append(out, d.Name+"="+d.DB)
		}
		return strings.Join(out, " ")
	}
	if got := in(Config{}); got != "blog-db=postgres plain-made-later=made-later shop-db-1-stock-s=Stock's shop-db-1=orders supa-db=postgres" {
		t.Fatal(got)
	}
	// One of them in the settings does not cover the others.
	c := Config{Sources: Sources{Databases: []Database{{Name: "shop", Container: "shop_db.1", DB: "orders"}, {Name: "plain", Container: "plain", DB: "postgres"}}}}
	if got := in(c); got != "blog-db=postgres plain-made-later=made-later shop-db-1-stock-s=Stock's supa-db=postgres" {
		t.Fatal(got)
	}
}

// Two clicks in a row: both are in the settings afterwards.
func TestChangesAtTheSameTime(t *testing.T) {
	m := newMachine()
	s := &Scheduler{ConfigPath: t.TempDir() + "/none.yaml", ManagedPath: writeConfig(t, minimal+"schedule: \"off\"\n"), Docker: m}
	names := []string{"blog-db", "plain", "shop-db-1", "supa-db", "/srv/uploads", "shop_files"}
	errs := make(chan error)
	for _, n := range names {
		go func() {
			_, err := s.Ask(t.Context(), plan.BackupAsk{Start: plan.BackupAdd, Database: n})
			errs <- err
		}()
	}
	for range names {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	c, err := LoadConfig(s.ManagedPath)
	if err != nil || len(c.Sources.Databases) != 4 || len(c.Sources.Paths) != 1 || len(c.Sources.Volumes) != 1 {
		t.Fatalf("%+v %v", c.Sources, err)
	}
	if left, _ := os.ReadDir(filepath.Dir(s.ManagedPath)); len(left) != 1 {
		t.Fatalf("left behind: %v", left)
	}
}

// What was left out of the settings, or came with another server's backups, is
// restored into the Postgres that runs here.
func TestRestoreOfWhatIsNotInTheSettings(t *testing.T) {
	m := newMachine()
	c := Sources{PostgresContainer: "pg", DBUser: "u", Databases: []Database{{Name: "plain", Container: "plain", DB: "postgres", User: "boss"}}}
	for _, w := range []struct {
		r    Restore
		want string // tag container user, or part of the error
	}{
		{Restore{Name: "zyphron"}, "zyphron-db pg u"},
		{Restore{Name: "plain"}, "zyphron-db-plain plain boss"},
		{Restore{Name: "shop-db-1"}, "zyphron-db-shop-db-1 shop_db.1 shop"},
		{Restore{Name: "old", Container: "shop_db.1"}, "zyphron-db-old shop_db.1 shop"},
		{Restore{Name: "old", Container: "elsewhere", User: "root"}, "zyphron-db-old elsewhere root"},
		{Restore{Name: "plain", Container: "elsewhere"}, "zyphron-db-plain elsewhere boss"},
		{Restore{Name: "old"}, `no database "old"`},
		{Restore{Name: "../x", Container: "plain"}, "no database"},
	} {
		src, err := w.r.source(t.Context(), m, c)
		if err != nil {
			if !strings.Contains(err.Error(), w.want) {
				t.Errorf("%+v: %v", w.r, err)
			}
		} else if got := src.tag + " " + src.container + " " + src.user; got != w.want {
			t.Errorf("%+v: %s, want %s", w.r, got, w.want)
		}
	}
}
