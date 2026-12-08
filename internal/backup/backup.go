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
}

// Run streams a pg_dump into the repository (no plaintext copy on disk) and
// backs up the paths. It returns the database snapshot id. A dump that fails
// part-way never survives as a snapshot.
func Run(ctx context.Context, d runtime.Execer, t Target, src Sources) (string, error) {
	if err := ensureImage(ctx, d, ResticImage); err != nil {
		return "", err
	}
	id, err := backupDatabase(ctx, d, t, src)
	if err != nil {
		return "", err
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
	return id, nil
}

func backupDatabase(ctx context.Context, d runtime.Execer, t Target, src Sources) (string, error) {
	pr, pw := io.Pipe()
	type result struct {
		code int
		err  error
	}
	var dumpErr strings.Builder
	dumpDone := make(chan result, 1)
	go func() {
		code, err := d.Exec(ctx, src.PostgresContainer,
			[]string{"pg_dump", "-U", src.DBUser, "-d", src.DBName, "--no-owner", "--no-privileges"}, nil, pw, &dumpErr)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d", code)
		}
		_ = pw.CloseWithError(err) // restic sees EOF either way; the error is handled below
		dumpDone <- result{code, err}
	}()
	out, rerr := restic(ctx, d, t, eofOnError{pr}, "backup", "--json", "--tag", TagDatabase, "--stdin", "--stdin-filename", dumpName)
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
		return "", fmt.Errorf("pg_dump %s: %v: %s", src.DBName, dump.err, lastLine(dumpErr.String()))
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

// RestoreTest restores the latest database snapshot into a throwaway
// postgres:17-alpine and checks that schema_migrations has rows.
func RestoreTest(ctx context.Context, d runtime.Execer, t Target) error {
	snaps, err := Snapshots(ctx, d, t)
	if err != nil {
		return err
	}
	found := false
	for _, s := range snaps {
		for _, tg := range s.Tags {
			found = found || tg == TagDatabase
		}
	}
	if !found {
		return errors.New("restore test: the repository has no database snapshot")
	}
	return restoreInto(ctx, d, t)
}

func restoreInto(ctx context.Context, d runtime.Execer, t Target) error {
	const image = "postgres:17-alpine"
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
		code, err := d.RunJob(ctx, t.job("dump", "--tag", TagDatabase, "latest", "/"+dumpName), nil, pw, &dumpErr)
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
	code, err = d.Exec(ctx, name, []string{"psql", "-U", "postgres", "-tAc", "select count(*) from schema_migrations"}, nil, &out, &psqlErr)
	if err != nil || code != 0 {
		return fmt.Errorf("restore test: count schema_migrations: exit %d %v: %s", code, err, lastLine(psqlErr.String()))
	}
	n, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil || n < 1 {
		return fmt.Errorf("restore test: schema_migrations has %q rows, want at least 1", strings.TrimSpace(out.String()))
	}
	return nil
}
