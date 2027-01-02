package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Sources is what a backup contains: one Postgres database, dumped through
// `docker exec`, and host paths.
type Sources struct {
	PostgresContainer string   `yaml:"postgres_container"`
	DBName            string   `yaml:"db_name"`
	DBUser            string   `yaml:"db_user"`
	Paths             []string `yaml:"paths"`
	// Volumes are named Docker volumes, backed up with the paths. A volume in
	// use is copied as it is at that moment: databases belong under Databases.
	Volumes []string `yaml:"volumes"`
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
		checkSQL: tables, min: 1}
}

// Run streams a pg_dump into the repository (no plaintext copy on disk) and
// backs up the paths. It returns the database snapshot id. A dump that fails
// part-way never survives as a snapshot.
func Run(ctx context.Context, d runtime.Execer, t Target, src Sources) (string, error) {
	if err := ensureImage(ctx, d, ResticImage); err != nil {
		return "", err
	}
	// Every source is attempted, whatever happened to the others; the failures
	// are reported together. An app's data matters no less than Zyphron's.
	var id string
	steps := []func() error{func() (err error) {
		if id, err = backupDatabase(ctx, d, t, zyphronSource(src)); err != nil {
			return fmt.Errorf("database zyphron: %w", err)
		}
		return nil
	}}
	for _, db := range src.Databases {
		steps = append(steps, func() error {
			if _, err := backupDatabase(ctx, d, t, db.source()); err != nil {
				return fmt.Errorf("database %s: %w", db.Name, err)
			}
			return nil
		})
	}
	if len(src.Paths)+len(src.Volumes) > 0 {
		steps = append(steps, func() error {
			if err := backupFiles(ctx, d, t, src); err != nil {
				return fmt.Errorf("files: %w", err)
			}
			return nil
		})
	}
	var errs []error
	ask := true // before the first, and whenever one failed
	for _, step := range steps {
		if ask {
			if err := answers(ctx, d, t); err != nil {
				return id, errors.Join(append(errs, err)...)
			}
		}
		err := step()
		if ask = err != nil; ask {
			errs = append(errs, err)
		}
	}
	return id, errors.Join(errs...)
}

// RunAll is a scheduled backup: every source, then the retention.
func RunAll(ctx context.Context, d runtime.Execer, c Config) (string, error) {
	id, err := Run(ctx, d, c.Target, c.Sources)
	if errors.Is(err, errNoAnswer) {
		return id, err
	}
	if ferr := Forget(ctx, d, c.Target, c.Sources, c.Keep); ferr != nil {
		err = errors.Join(err, fmt.Errorf("retention: %w", ferr))
	}
	return id, err
}

// backupHost is the host name in every snapshot: each runs in a new container,
// whose random name would hide the previous snapshot from restic. It is the same
// for one installed system, and another one on a new server.
var backupHost = hostName("/etc/machine-id")

func hostName(machineID string) string {
	id, err := os.ReadFile(machineID) //nolint:gosec // a fixed path
	if err != nil || len(bytes.TrimSpace(id)) == 0 {
		return "zyphron"
	}
	sum := sha256.Sum256(append([]byte("zyphron backup "), bytes.TrimSpace(id)...)) // the id itself is not to be shown around
	return "zyphron-" + hex.EncodeToString(sum[:4])
}

// errOthers keeps a new server from backing up before anybody restored the old
// one's data: its empty databases would be the latest, and push the real ones out.
var errOthers = errors.New(`nothing is backed up here yet, because the storage holds the backups of another server, and new ones would take their place. ` +
	`If this server replaces it, restore what you need first, then press "Back up now" (or: sudo zyphron backup run). ` +
	`If the other server still runs, give this one a place of its own`)

// onlyOthers reports whether snaps has Zyphron's backups, and none of them made here.
func onlyOthers(snaps []Snapshot) bool {
	others := false
	for _, s := range snaps {
		if !slices.ContainsFunc(s.Tags, func(t string) bool { return strings.HasPrefix(t, TagDatabase) || strings.HasPrefix(t, TagFiles) }) {
			continue
		}
		if s.Host == backupHost {
			return false
		}
		others = true
	}
	return others
}

// Forget removes the snapshots of src that keep does not keep, and the data
// only they used. It counts snapshots, not age, so a source whose backups fail
// keeps its last ones; snapshots of anything else stay.
func Forget(ctx context.Context, d runtime.Execer, t Target, src Sources, keep Keep) error {
	args := []string{"forget", "--prune", "--group-by", "tags", "--retry-lock", "10m",
		"--keep-daily", strconv.Itoa(keep.Daily), "--keep-weekly", strconv.Itoa(keep.Weekly), "--keep-monthly", strconv.Itoa(keep.Monthly),
		"--tag", TagDatabase, "--tag", TagFiles, "--tag", tagPartial}
	for _, db := range src.Databases {
		args = append(args, "--tag", db.source().tag)
	}
	// A run that was killed leaves its lock; unlock removes only stale ones.
	if _, err := restic(ctx, d, t, nil, "unlock"); err != nil {
		return err
	}
	if err := markAhead(ctx, d, t); err != nil {
		return err
	}
	_, err := restic(ctx, d, t, nil, args...)
	return err
}

// markAhead tags the snapshots dated later than now, and untags those whose time
// has come. Retention keeps the latest of each day and counts by tags: among the
// others, one dated ahead would have every new backup removed as soon as it is made.
func markAhead(ctx context.Context, d runtime.Execer, t Target) error {
	snaps, err := Snapshots(ctx, d, t)
	if err != nil {
		return err
	}
	now := time.Now()
	var add, remove []string
	for _, s := range snaps {
		ours := slices.ContainsFunc(s.Tags, func(t string) bool { return strings.HasPrefix(t, TagDatabase) || strings.HasPrefix(t, TagFiles) })
		switch marked := slices.Contains(s.Tags, tagAhead); {
		case ours && !marked && s.ahead(now):
			add = append(add, s.ID)
		case marked && !s.ahead(now):
			remove = append(remove, s.ID)
		}
	}
	for flag, ids := range map[string][]string{"--add": add, "--remove": remove} {
		if len(ids) == 0 {
			continue
		}
		if _, err := restic(ctx, d, t, nil, append([]string{"tag", "--retry-lock", "10m", flag, tagAhead}, ids...)...); err != nil {
			return err
		}
	}
	return nil
}

// backupFiles backs up the host paths and named volumes as one snapshot. A
// source that does not exist is an error, and the others are backed up: Docker
// would otherwise create it, and its backup would be empty.
func backupFiles(ctx context.Context, d runtime.Execer, t Target, src Sources) error {
	var missing, volumes []string
	for _, v := range src.Volumes {
		if h, ok := d.(interface {
			HasVolume(ctx context.Context, name string) (bool, error)
		}); ok {
			if have, err := h.HasVolume(ctx, v); err != nil {
				return err
			} else if !have {
				missing = append(missing, "there is no Docker volume "+v)
				continue
			}
		}
		volumes = append(volumes, v)
	}
	gone := func() error {
		if len(missing) == 0 {
			return nil
		}
		return fmt.Errorf("not backed up: %s (if it is gone for good, take it out of the backups)", strings.Join(missing, ", "))
	}
	for paths := slices.Clone(src.Paths); len(paths)+len(volumes) > 0; {
		out, code, said, err := resticFiles(ctx, d, t, paths, volumes)
		if err != nil {
			// The agent does not see every folder itself (ProtectHome); Docker does.
			if i := missingPath(err, paths); i >= 0 {
				missing = append(missing, "there is no folder "+paths[i])
				paths = slices.Delete(paths, i, i+1)
				continue
			}
			return errors.Join(gone(), fmt.Errorf("restic backup: %w", err))
		}
		if code != 0 {
			err = fmt.Errorf("restic backup: exit %d: %s", code, lastLine(said))
			// 3: a snapshot without the files that could not be read. It must not
			// push complete ones out.
			if id := summaryID(out); code == 3 && id != "" {
				tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
				defer cancel()
				if _, terr := restic(tctx, d, t, nil, "tag", "--retry-lock", "1m", "--set", tagPartial, id); terr != nil {
					err = errors.Join(err, fmt.Errorf("mark the snapshot %s as incomplete: %w", id, terr))
				}
			}
			return errors.Join(gone(), err)
		}
		break
	}
	return gone()
}

func resticFiles(ctx context.Context, d runtime.Execer, t Target, paths, volumes []string) (out []byte, code int, said string, err error) {
	args := append([]string{"backup", "--json", "--host", backupHost, "--tag", TagFiles}, srcPaths(paths)...)
	for _, v := range volumes {
		args = append(args, "/volumes/"+v)
	}
	if strings.HasPrefix(t.Repo, "/") { // the backups are not part of themselves
		args = append(args, "--exclude", globEscape.Replace(srcPath(t.Repo)))
	}
	j := t.job(args...)
	for _, p := range paths {
		j.Mounts = append(j.Mounts, plan.Mount{Source: p, Target: srcPath(p), ReadOnly: true})
	}
	for _, v := range volumes {
		j.Binds = append(j.Binds, v+":/volumes/"+v+":ro")
	}
	var o, e bytes.Buffer
	code, err = d.RunJob(ctx, j, nil, &o, &e)
	return o.Bytes(), code, e.String(), err
}

// globEscape makes a path a restic pattern that matches only that path.
var globEscape = strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`)

// missingPath is the index of the path Docker refuses to mount in err, or -1.
func missingPath(err error, paths []string) int {
	_, p, ok := strings.Cut(err.Error(), "bind source path does not exist: ")
	if !ok {
		return -1
	}
	return slices.IndexFunc(paths, func(x string) bool { return path.Clean(x) == path.Clean(strings.TrimSpace(p)) })
}

// rolesSQL renders, as one statement, the creation of every role the database's
// server has. pg_dump writes who owns and may use each table but not the roles
// themselves, and a restore elsewhere would stop at the first one missing.
// Roles that exist are left exactly as they are. Passwords are not included.
const rolesSQL = `select 'do $zyphron$ declare made text[] := array[]::text[]; begin '
 || coalesce((select string_agg(format('if not exists (select from pg_catalog.pg_roles where rolname = %L) then create role %I%s%s%s%s%s%s%s; made := made || %L::text; end if; ',
   rolname, rolname, case when rolsuper then ' superuser' end, case when not rolinherit then ' noinherit' end, case when rolcreaterole then ' createrole' end,
   case when rolcreatedb then ' createdb' end, case when rolcanlogin then ' login' end, case when rolreplication then ' replication' end,
   case when rolbypassrls then ' bypassrls' end, rolname), '' order by rolname) from pg_catalog.pg_roles where rolname !~ '^pg_'), '')
 || coalesce((select string_agg(format('if %L = any(made) then grant %I to %I; end if; ', m.rolname, g.rolname, m.rolname), '' order by g.rolname, m.rolname)
   from pg_catalog.pg_auth_members a join pg_catalog.pg_roles g on g.oid = a.roleid join pg_catalog.pg_roles m on m.oid = a.member where m.rolname !~ '^pg_'), '')
 || 'end $zyphron$;'`

// dump writes src with its owners, privileges and roles to w.
func dump(ctx context.Context, d runtime.Execer, src dbSource, w io.Writer, errs io.Writer) error {
	var roles strings.Builder
	code, err := d.Exec(ctx, src.container, []string{"psql", "-U", src.user, "-d", src.db, "-v", "ON_ERROR_STOP=1", "-tAc", rolesSQL}, nil, &roles, errs)
	if err == nil && code != 0 {
		err = fmt.Errorf("list roles: exit %d", code)
	}
	if err == nil && strings.Count(roles.String(), "$zyphron$") != 2 {
		err = errors.New("list roles: a role's name contains $zyphron$")
	}
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, roles.String()+"\n"); err != nil {
		return err
	}
	code, err = d.Exec(ctx, src.container, []string{"pg_dump", "-U", src.user, "-d", src.db}, nil, w, errs)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d", code)
	}
	return err
}

func backupDatabase(ctx context.Context, d runtime.Execer, t Target, src dbSource) (string, error) {
	pr, pw := io.Pipe()
	var dumpErr strings.Builder
	dumpDone := make(chan error, 1)
	go func() {
		err := dump(ctx, d, src, pw, &dumpErr)
		_ = pw.CloseWithError(err) // restic sees EOF either way; the error is handled below
		dumpDone <- err
	}()
	out, rerr := restic(ctx, d, t, eofOnError{pr}, "backup", "--json", "--host", backupHost, "--tag", src.tag, "--stdin", "--stdin-filename", src.file)
	_ = pr.Close()
	derr := <-dumpDone
	id := summaryID(out)
	if derr != nil && rerr != nil && errors.Is(derr, io.ErrClosedPipe) {
		return "", rerr // restic went first, and says why
	}
	if derr != nil {
		if id != "" {
			// The dump usually failed because ctx ended: the cleanup must not.
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			_, ferr := restic(fctx, d, t, nil, "forget", "--retry-lock", "1m", id)
			cancel()
			if ferr != nil {
				return "", fmt.Errorf("pg_dump failed (%v: %s) and the partial snapshot %s could not be removed: %w",
					derr, lastLine(dumpErr.String()), id, ferr)
			}
		}
		return "", fmt.Errorf("pg_dump %s: %v: %s", src.db, derr, lastLine(dumpErr.String()))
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
	if err := ensureImage(ctx, d, ResticImage); err != nil {
		return err
	}
	if err := answers(ctx, d, t); err != nil {
		return err
	}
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

// testPrefix begins the names of the throwaway Postgres containers.
const testPrefix = "zyphron-restore-test-"

// removeLeftovers removes what an agent that was killed left of a restore test:
// a copy of all data that nothing else would ever remove.
func removeLeftovers(ctx context.Context, docker runtime.Execer) error {
	d, ok := docker.(interface {
		List(ctx context.Context) ([]runtime.Observed, error)
	})
	if !ok {
		return nil
	}
	cs, err := d.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range cs {
		if c.Labels[runtime.LabelJob] == "true" && strings.HasPrefix(c.Name, testPrefix) {
			errs = append(errs, docker.Remove(ctx, c.ID))
		}
	}
	return errors.Join(errs...)
}

func restoreInto(ctx context.Context, d runtime.Execer, t Target, src dbSource) error {
	image := src.image
	if err := ensureImage(ctx, d, image); err != nil {
		return err
	}
	name := testPrefix + strconv.FormatInt(time.Now().UnixNano(), 36)
	// Bounded: a restore test must not take memory from the apps it protects. And
	// without a network: it holds everything, and asks nobody for a password.
	id, err := d.StartJob(ctx, name, runtime.Job{Image: image, Env: map[string]string{"POSTGRES_HOST_AUTH_METHOD": "trust"},
		MemoryMB: restoreTestMemoryMB, Network: "none"})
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

	snapshot, err := pick(ctx, d, t, src.tag, "")
	if err != nil {
		return err
	}
	var out, psqlErr strings.Builder
	// Owners and extensions need a superuser, which is not postgres in every
	// image (Supabase's is supabase_admin).
	user := ""
	for _, u := range []string{"postgres", src.user} {
		out.Reset()
		if code, err := d.Exec(ctx, name, []string{"psql", "-U", u, "-d", "postgres", "-tAc", "select rolsuper from pg_roles where rolname = current_user"},
			nil, &out, &psqlErr); err == nil && code == 0 && strings.TrimSpace(out.String()) == "t" {
			user = u
			break
		}
	}
	if user == "" {
		return fmt.Errorf("restore test: neither postgres nor %s is a superuser in %s", src.user, image)
	}
	// An empty database: such an image fills the one named postgres itself.
	const into = "zyphron_restore_test"
	if code, err := d.Exec(ctx, name, []string{"createdb", "-U", user, "-T", "template0", into}, nil, nil, &psqlErr); err != nil || code != 0 {
		return fmt.Errorf("restore test: create a database: exit %d %v: %s", code, err, lastLine(psqlErr.String()))
	}
	if err := load(ctx, d, t, src, snapshot, name, user, into); err != nil {
		return fmt.Errorf("restore test: %w", err)
	}
	out.Reset()
	psqlErr.Reset()
	code, err := d.Exec(ctx, name, []string{"psql", "-U", user, "-d", into, "-tAc", src.checkSQL}, nil, &out, &psqlErr)
	if err != nil || code != 0 {
		return fmt.Errorf("restore test: count %s: exit %d %v: %s", src.checkWhat, code, err, lastLine(psqlErr.String()))
	}
	n, err := strconv.Atoi(strings.TrimSpace(out.String()))
	if err != nil || n < src.min {
		return fmt.Errorf("restore test: %q %s, want at least %d", strings.TrimSpace(out.String()), src.checkWhat, src.min)
	}
	return nil
}
