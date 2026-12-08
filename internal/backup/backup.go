package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Sources is what a backup contains: one Postgres database, dumped through
// `docker exec`, and host paths.
type Sources struct {
	PostgresContainer string   `yaml:"postgres_container"`
	DBName            string   `yaml:"db_name"`
	DBUser            string   `yaml:"db_user"`
	Paths             []string `yaml:"paths"`
	// Databases are further Postgres databases to back up: adopted app
	// databases. Each has its own snapshots and restore test.
	Databases []Database `yaml:"databases"`
}

// Database is a further Postgres database, dumped with pg_dump in its container.
type Database struct {
	Name      string `yaml:"name"` // its snapshots' tag (zyphron-db-<name>) and dump file
	Container string `yaml:"container"`
	DB        string `yaml:"db"`
	User      string `yaml:"user"`
	// RestoreImage is the Postgres its restore test loads the dump into: the
	// database's major version or newer (default postgres:17-alpine).
	RestoreImage string `yaml:"restore_image"`
}

// dbSource is one database's dump: where it comes from, where it goes, and
// what a restore of it must show.
type dbSource struct {
	label, tag, file    string
	container, db, user string
	image               string
	checkSQL, checkWhat string
	min                 int
}

const restoreImage = "postgres:17-alpine"

func zyphronSource(src Sources) dbSource {
	return dbSource{label: "zyphron", tag: TagDatabase, file: dumpName, container: src.PostgresContainer, db: src.DBName,
		user: src.DBUser, image: restoreImage, checkSQL: "select count(*) from schema_migrations", checkWhat: "schema_migrations rows", min: 1}
}

func (db Database) source() dbSource {
	image := db.RestoreImage
	if image == "" {
		image = restoreImage
	}
	return dbSource{label: db.Name, tag: TagDatabase + "-" + db.Name, file: db.Name + ".sql", container: db.Container, db: db.DB,
		user: db.User, image: image, checkWhat: "tables",
		checkSQL: "select count(*) from information_schema.tables where table_schema not in ('pg_catalog', 'information_schema')", min: 1}
}

// Run streams a pg_dump into the repository (no plaintext copy on disk) and
// backs up the paths. It returns the database snapshot id. A dump that fails
// part-way never survives as a snapshot.
func Run(ctx context.Context, d runtime.Execer, t Target, src Sources) (string, error) {
	if err := ensureImage(ctx, d, ResticImage); err != nil {
		return "", err
	}
	id, err := backupDatabase(ctx, d, t, zyphronSource(src))
	if err != nil {
		return "", err
	}
	// Every further database is attempted; the failures are reported together.
	var errs []error
	for _, db := range src.Databases {
		if _, err := backupDatabase(ctx, d, t, db.source()); err != nil {
			errs = append(errs, fmt.Errorf("database %s: %w", db.Name, err))
		}
	}
	if len(src.Paths) > 0 {
		j := t.job(append([]string{"backup", "--json", "--tag", TagFiles}, srcPaths(src.Paths)...)...)
		for _, p := range src.Paths {
			j.Binds = append(j.Binds, p+":"+srcPath(p)+":ro")
		}
		var errb strings.Builder
		code, err := d.RunJob(ctx, j, nil, io.Discard, &errb)
		if err != nil {
			return id, fmt.Errorf("restic backup (files): %w", err)
		}
		if code != 0 {
			return id, fmt.Errorf("restic backup (files): exit %d: %s", code, lastLine(errb.String()))
		}
	}
	return id, errors.Join(errs...)
}

func backupDatabase(ctx context.Context, d runtime.Execer, t Target, src dbSource) (string, error) {
	pr, pw := io.Pipe()
	type result struct {
		code int
		err  error
	}
	var dumpErr strings.Builder
	dumpDone := make(chan result, 1)
	go func() {
		code, err := d.Exec(ctx, src.container,
			[]string{"pg_dump", "-U", src.user, "-d", src.db, "--no-owner", "--no-privileges"}, nil, pw, &dumpErr)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d", code)
		}
		_ = pw.CloseWithError(err) // restic sees EOF either way; the error is handled below
		dumpDone <- result{code, err}
	}()
	out, rerr := restic(ctx, d, t, eofOnError{pr}, "backup", "--json", "--tag", src.tag, "--stdin", "--stdin-filename", src.file)
	_ = pr.Close()
	dump := <-dumpDone
	id := summaryID(out)
	if dump.err != nil {
		if id != "" {
			// The dump usually failed because ctx ended: the cleanup must not.
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			_, ferr := restic(fctx, d, t, nil, "forget", id)
			cancel()
			if ferr != nil {
				return "", fmt.Errorf("pg_dump failed (%v: %s) and the partial snapshot %s could not be removed: %w",
					dump.err, lastLine(dumpErr.String()), id, ferr)
			}
		}
		return "", fmt.Errorf("pg_dump %s: %v: %s", src.db, dump.err, lastLine(dumpErr.String()))
	}
	if rerr != nil {
		return "", rerr
	}
	if id == "" {
		return "", errors.New("restic backup: no snapshot id in output")
	}
	return id, nil
}

// restoreTestMemoryMB caps the throwaway Postgres of a restore test.
const restoreTestMemoryMB = 512

// ensureImage pulls image unless the runtime already has it: restic is pinned
// to a version, and any postgres:17 serves a restore test.
func ensureImage(ctx context.Context, d runtime.Execer, image string) error {
	if h, ok := d.(interface {
		HasImage(ctx context.Context, image string) (bool, error)
	}); ok {
		if have, err := h.HasImage(ctx, image); err == nil && have {
			return nil
		}
	}
	return d.Pull(ctx, image)
}

// eofOnError turns a pipe closed with an error into a clean EOF, so the copy
// into restic's stdin ends; the dump's own result decides success.
type eofOnError struct{ r io.Reader }

func (e eofOnError) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, io.EOF
	}
	return n, err
}

func srcPaths(ps []string) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = srcPath(p)
	}
	return out
}

// RestoreTest restores the latest snapshot of Zyphron's database into a
// throwaway Postgres and checks that schema_migrations has rows, then does the
// same for each further database (checking it has tables). Every database is
// tested; the failures are reported together.
func RestoreTest(ctx context.Context, d runtime.Execer, t Target, dbs []Database) error {
	snaps, err := Snapshots(ctx, d, t)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, s := range snaps {
		for _, tg := range s.Tags {
			have[tg] = true
		}
	}
	srcs := []dbSource{zyphronSource(Sources{})}
	for _, db := range dbs {
		srcs = append(srcs, db.source())
	}
	var errs []error
	for _, src := range srcs {
		err := error(nil)
		if !have[src.tag] {
			err = errors.New("the repository has no snapshot of it")
		} else {
			err = restoreInto(ctx, d, t, src)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("restore test of database %s: %w", src.label, err))
		}
	}
	return errors.Join(errs...)
}

func restoreInto(ctx context.Context, d runtime.Execer, t Target, src dbSource) error {
	image := src.image
	if err := ensureImage(ctx, d, image); err != nil {
		return err
	}
	name := "zyphron-restore-test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	// Bounded: a restore test must not take memory from the apps it protects.
	id, err := d.StartJob(ctx, name, runtime.Job{Image: image, Env: map[string]string{"POSTGRES_HOST_AUTH_METHOD": "trust"},
		MemoryMB: restoreTestMemoryMB})
	if err != nil {
		return fmt.Errorf("restore test: %w", err)
	}
	defer func() { _ = d.Remove(context.Background(), id) }()
	// The image's init phase runs a server without TCP; TCP readiness means the real server is up.
	deadline := time.Now().Add(60 * time.Second)
	for {
		code, err := d.Exec(ctx, name, []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}, nil, nil, nil)
		if err == nil && code == 0 {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("restore test: throwaway postgres did not become ready")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}

	pr, pw := io.Pipe()
	var dumpErr strings.Builder
	dumped := make(chan error, 1)
	go func() {
		code, err := d.RunJob(ctx, t.job("dump", "--tag", src.tag, "latest", "/"+src.file), nil, pw, &dumpErr)
		if err == nil && code != 0 {
			err = fmt.Errorf("restic dump: exit %d: %s", code, lastLine(dumpErr.String()))
		}
		_ = pw.CloseWithError(err)
		dumped <- err
	}()
	var psqlErr strings.Builder
	code, err := d.Exec(ctx, name, []string{"psql", "-U", "postgres", "-q", "-v", "ON_ERROR_STOP=1"}, eofOnError{pr}, io.Discard, &psqlErr)
	_ = pr.Close()
	if derr := <-dumped; derr != nil {
		return fmt.Errorf("restore test: %w", derr)
	}
	if err != nil || code != 0 {
		return fmt.Errorf("restore test: psql exit %d %v: %s", code, err, lastLine(psqlErr.String()))
	}
	var out strings.Builder
	code, err = d.Exec(ctx, name, []string{"psql", "-U", "postgres", "-tAc", src.checkSQL}, nil, &out, &psqlErr)
	if err != nil || code != 0 {
		return fmt.Errorf("restore test: count %s: exit %d %v: %s", src.checkWhat, code, err, lastLine(psqlErr.String()))
	}
	n, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil || n < src.min {
		return fmt.Errorf("restore test: %q %s, want at least %d", strings.TrimSpace(out.String()), src.checkWhat, src.min)
	}
	return nil
}
