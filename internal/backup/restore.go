package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Restore says which database to bring back and where to.
type Restore struct {
	Name      string // "zyphron", or a name under sources.databases
	Snapshot  string // a snapshot id; "" is the latest
	Into      string // the database to create or fill; "" makes <db>_restored_<time>
	Container string // the Postgres container; "" is the one it was backed up from
}

// pgName is what a restore accepts as a database name: it needs no quoting.
var pgName = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

var notPGName = regexp.MustCompile(`[^a-z0-9_]`)

// restoredName is what a copy of db is called. The live one may have a name that
// needs quoting, or no room for more.
func restoredName(db string, at time.Time) string {
	base := notPGName.ReplaceAllString(strings.ToLower(db), "_")
	if base == "" || base[0] >= '0' && base[0] <= '9' {
		base = "_" + base
	}
	return base[:min(len(base), 38)] + at.UTC().Format("_restored_20060102_150405")
}

// tables counts a database's tables outside Postgres's own schemas.
const tables = "select count(*) from information_schema.tables where table_schema not in ('pg_catalog', 'information_schema')"

// RestoreDatabase loads a snapshot into a new database, or one that exists and
// is empty, and returns its name. It never touches a database with data: the
// owner checks the restored one and switches over. A restore that fails leaves
// nothing behind.
func RestoreDatabase(ctx context.Context, d runtime.Execer, t Target, srcs Sources, r Restore) (string, error) {
	src, err := srcs.find(r.Name)
	if err != nil {
		return "", err
	}
	if r.Container != "" {
		src.container = r.Container
	}
	into := r.Into
	if into == "" {
		into = restoredName(src.db, time.Now())
	}
	if !pgName.MatchString(into) {
		return "", fmt.Errorf("database name %q: use lowercase letters, digits and _, starting with a letter", into)
	}
	if err := ensureImage(ctx, d, ResticImage); err != nil {
		return "", err
	}
	snapshot, err := pick(ctx, d, t, src.tag, r.Snapshot)
	if err != nil {
		return "", err
	}
	query := func(db, sql string) (string, error) {
		var out, errb strings.Builder
		code, err := d.Exec(ctx, src.container, []string{"psql", "-U", src.user, "-d", db, "-v", "ON_ERROR_STOP=1", "-tAc", sql}, nil, &out, &errb)
		if err != nil {
			return "", err
		}
		if code != 0 {
			return "", fmt.Errorf("psql in %s: %s", src.container, lastLine(errb.String()))
		}
		return strings.TrimSpace(out.String()), nil
	}
	exists, err := query("postgres", "select count(*) from pg_database where datname = '"+into+"'")
	if err != nil {
		return "", err
	}
	created := exists == "0"
	if created {
		if _, err := query("postgres", "create database "+into); err != nil {
			return "", err
		}
	} else if n, err := query(into, tables); err != nil {
		return "", err
	} else if n != "0" {
		return "", fmt.Errorf("database %s is not empty (%s tables); restore into a new name and switch over once you have checked it", into, n)
	}
	err = load(ctx, d, t, src, snapshot, src.container, src.user, into)
	if err == nil {
		var n string
		if n, err = query(into, tables); err == nil && n == "0" {
			err = errors.New("the restored database has no tables")
		}
	}
	if err != nil {
		if created {
			// Also when ctx ended.
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_, _ = d.Exec(cctx, src.container, []string{"dropdb", "-U", src.user, "--if-exists", "--force", into}, nil, nil, nil)
		}
		return "", fmt.Errorf("restore %s: %w", r.Name, err)
	}
	return into, nil
}

// find is the source called name.
func (s Sources) find(name string) (dbSource, error) {
	if name == "zyphron" {
		return zyphronSource(s), nil
	}
	names := []string{"zyphron"}
	for _, db := range s.Databases {
		if db.Name == name {
			return db.source(), nil
		}
		names = append(names, db.Name)
	}
	return dbSource{}, fmt.Errorf("no database %q in the backup settings (there are: %s)", name, strings.Join(names, ", "))
}

// pick finds the snapshot id (or a prefix; "" is the latest) with tag, so a
// restore cannot load another database's dump.
func pick(ctx context.Context, d runtime.Execer, t Target, tag, id string) (string, error) {
	snaps, err := Snapshots(ctx, d, t) // oldest first
	if err != nil {
		return "", err
	}
	for _, s := range slices.Backward(snaps) {
		if slices.Contains(s.Tags, tag) && strings.HasPrefix(s.ID, id) {
			return s.ID, nil
		}
	}
	if id == "" {
		return "", fmt.Errorf("the repository has no snapshot tagged %s", tag)
	}
	return "", fmt.Errorf("no snapshot %s tagged %s (see `zyphron backup list`)", id, tag)
}

// dumpEnd is what pg_dump writes last (newer ones add a \unrestrict line).
const dumpEnd = "-- PostgreSQL database dump complete"

// tail keeps the end of what is written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	t.b = t.b[max(0, len(t.b)-1024):]
	return len(p), nil
}

// load streams a dump into a database in one transaction, committed only once
// the whole dump has arrived: a dump cut short would otherwise look complete.
// restic cannot tell: one whose agent was killed is a snapshot like any other.
func load(ctx context.Context, d runtime.Execer, t Target, src dbSource, snapshot, container, user, db string) error {
	pr, pw := io.Pipe()
	dumped := make(chan error, 1)
	go func() {
		var errb strings.Builder
		_, err := io.WriteString(pw, "begin;\n")
		if err == nil {
			var code int
			var end tail
			code, err = d.RunJob(ctx, t.job("dump", snapshot, "/"+src.file), nil, io.MultiWriter(pw, &end), &errb)
			if err == nil && code != 0 {
				err = fmt.Errorf("restic dump: exit %d: %s", code, lastLine(errb.String()))
			}
			if err == nil && !bytes.Contains(end.b, []byte(dumpEnd)) {
				err = fmt.Errorf("the backup %.8s was cut short while it was made: use another one", snapshot)
			}
		}
		if err == nil {
			_, err = io.WriteString(pw, "\ncommit;\n")
		}
		_ = pw.Close() // without the commit, Postgres rolls back
		dumped <- err
	}()
	var errb strings.Builder
	code, err := d.Exec(ctx, container, []string{"psql", "-U", user, "-d", db, "-q", "-v", "ON_ERROR_STOP=1"}, pr, io.Discard, &errb)
	_ = pr.Close()
	derr := <-dumped
	if code != 0 && errb.Len() > 0 { // psql's own complaint explains a broken pipe
		return fmt.Errorf("psql exit %d: %s", code, lastLine(errb.String()))
	}
	return errors.Join(derr, err)
}

// RestoreFiles writes the files and volumes of a snapshot ("" for the latest)
// under dir, which must be new or empty: host paths at dir/src/<path>, volumes
// at dir/volumes/<name>.
func RestoreFiles(ctx context.Context, d runtime.Execer, t Target, snapshot, dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if have, err := os.ReadDir(dir); err != nil {
		return err
	} else if len(have) > 0 {
		return fmt.Errorf("%s is not empty", dir)
	}
	if err := ensureImage(ctx, d, ResticImage); err != nil {
		return err
	}
	id, err := pick(ctx, d, t, TagFiles, snapshot)
	if err != nil {
		part, perr := pick(ctx, d, t, tagPartial, snapshot)
		switch {
		case perr != nil:
			return err
		case snapshot == "":
			return fmt.Errorf("there are only incomplete backups of the files; the latest is --snapshot %s", part)
		}
		id = part // asked for by name
	}
	j := t.job("restore", id, "--target", "/restore")
	j.Binds = append(j.Binds, dir+":/restore")
	var errb strings.Builder
	code, err := d.RunJob(ctx, j, nil, io.Discard, &errb)
	if err != nil {
		return fmt.Errorf("restic restore: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("restic restore: exit %s: %s", strconv.Itoa(code), lastLine(errb.String()))
	}
	return nil
}
