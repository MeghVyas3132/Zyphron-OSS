package backup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// config is the settings in use, and whether the dashboard wrote them. The
// owner's own file comes first.
func (s *Scheduler) config() (Config, bool, error) {
	c, err := LoadConfig(s.ConfigPath)
	if errors.Is(err, fs.ErrNotExist) && s.ManagedPath != "" {
		c, err = LoadConfig(s.ManagedPath)
		return c, true, err
	}
	return c, false, err
}

func (s *Scheduler) passwordPath() string {
	return filepath.Join(filepath.Dir(s.ManagedPath), "backup-password")
}

// pending is a setup whose storage was not reached yet.
func (s *Scheduler) pending() string { return s.ManagedPath + ".new" }

// prepare writes the settings a setup asks for beside the ones in use, for the
// loop to try.
func (s *Scheduler) prepare(ctx context.Context, q *plan.BackupSetupAsk) error {
	if s.ManagedPath == "" || q == nil {
		return errors.New("this agent cannot set up backups")
	}
	paths := Config{}.own(s.ManagedPath)[:2]
	t, err := setupTarget(*q, paths)
	if err != nil {
		return err
	}
	s.mu.Lock()
	busy := s.running != "" || s.asked != nil
	s.mu.Unlock()
	if busy {
		return errors.New("something is running already; ask again when it is done")
	}
	password := strings.TrimSpace(q.Password)
	if password == "" {
		// One from a setup that failed is used again: the owner may have written
		// it down, and the storage may hold a repository made with it.
		if b, err := os.ReadFile(s.passwordPath()); err == nil && len(b) > 0 {
			password = strings.TrimSpace(string(b))
		} else {
			password = rand.Text()
		}
	}
	if strings.ContainsAny(password, "\r\n") {
		return errors.New("the password must be one line")
	}
	if err := writeSecret(s.passwordPath(), []byte(password+"\n")); err != nil {
		return err
	}
	t.PasswordFile = s.passwordPath()
	c := Config{Target: t, Schedule: "0 3 * * *", TestSchedule: "30 4 * * 0", Timezone: "UTC", Keep: Keep{Daily: 7, Weekly: 4, Monthly: 6},
		Sources: Sources{PostgresContainer: "zyphron-postgres", DBName: "zyphron", DBUser: "zyphron",
			Paths: paths, Volumes: []string{"zyphron-caddy-data"}}}
	dbs, files := s.found(ctx, c)
	c.Sources.Databases = dbs
	for _, f := range files {
		c.addFiles(f)
	}
	if err := s.write(s.pending(), c); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked, s.setupErr = &plan.BackupAsk{Start: plan.BackupSetup}, nil
	select {
	case s.wakeup() <- struct{}{}:
	default:
	}
	return nil
}

// setupTarget is where a setup's backups go.
func setupTarget(q plan.BackupSetupAsk, sources []string) (Target, error) {
	where := strings.TrimSpace(q.Where)
	if strings.HasPrefix(where, "/") {
		if path.Clean(where) == "/" {
			return Target{}, errors.New("name a folder for the backups, not the whole disk")
		}
		for _, p := range sources {
			if in := path.Clean(where) + "/"; strings.HasPrefix(in, p+"/") || strings.HasPrefix(p+"/", in) {
				return Target{}, fmt.Errorf("%s is itself backed up: use another folder", p)
			}
		}
		return Target{Repo: path.Clean(where)}, nil
	}
	u, err := url.Parse(where)
	switch {
	case err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http":
		return Target{}, errors.New("say where the backups go: a bucket like https://s3.example.com/my-backups, or a folder like /mnt/backups")
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return Target{}, errors.New("the address must be only the bucket's: put the keys in their own fields")
	case strings.Trim(u.Path, "/") == "":
		return Target{}, errors.New("the address needs the bucket's name: https://s3.example.com/my-backups")
	case q.KeyID == "" || q.Secret == "":
		return Target{}, errors.New("a bucket needs its access key and secret key")
	}
	return Target{Repo: "s3:" + u.Scheme + "://" + u.Host + "/" + strings.Trim(u.Path, "/"),
		Env: map[string]string{"AWS_ACCESS_KEY_ID": strings.TrimSpace(q.KeyID), "AWS_SECRET_ACCESS_KEY": strings.TrimSpace(q.Secret)}}, nil
}

// setupTimeout is short: somebody waits, and storage that works answers in
// seconds.
const setupTimeout = 90 * time.Second

// setUp opens or creates the repository of a pending setup. Only then are its
// settings used, and the first backup follows at once.
func (s *Scheduler) setUp(ctx context.Context) error {
	defer s.runs(plan.BackupSetup)()
	c, err := LoadConfig(s.pending())
	if err == nil {
		err = ensureImage(ctx, s.Docker, ResticImage) // may take longer than the storage may
	}
	if err == nil {
		cctx, cancel := context.WithTimeout(ctx, setupTimeout)
		defer cancel()
		err = s.create(cctx, c)
	}
	if err == nil {
		err = os.Rename(s.pending(), s.ManagedPath)
	}
	if err != nil {
		s.Log.Error("set up backups", "err", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setupErr = err
	return err
}

func (s *Scheduler) write(file string, c Config) error {
	if err := c.check(); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return writeSecret(file, append([]byte("# Written by Zyphron's dashboard. /etc/zyphron/backup.yaml, if there is one, is used instead.\n"), b...))
}

func writeSecret(file string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil { //nolint:gosec // one of our two names in the agent's directory
		return err
	}
	return os.Rename(tmp, file)
}

// addFiles adds a folder or a named volume.
func (c *Config) addFiles(name string) {
	if strings.HasPrefix(name, "/") {
		c.Sources.Paths = append(slices.Clone(c.Sources.Paths), name)
	} else {
		c.Sources.Volumes = append(slices.Clone(c.Sources.Volumes), name)
	}
}

// cover adds a database, volume or folder of an app to the settings.
func (s *Scheduler) cover(ctx context.Context, c Config, name string) (Config, error) {
	dbs, files := s.found(ctx, c)
	if i := slices.IndexFunc(dbs, func(d Database) bool { return d.Name == name }); i >= 0 {
		c.Sources.Databases = append(slices.Clone(c.Sources.Databases), dbs[i])
	} else if slices.Contains(files, name) {
		c.addFiles(name)
	} else {
		return c, fmt.Errorf("nothing called %q runs here without a backup", name)
	}
	return c, s.write(s.ManagedPath, c)
}

// drop takes a database, volume or folder out of the settings. Its snapshots
// stay. What Zyphron itself needs cannot be left out.
func (s *Scheduler) drop(c Config, name string) (Config, error) {
	if own := c.own(s.ManagedPath); name == "zyphron" || slices.Contains(own, name) {
		return c, fmt.Errorf("%s belongs to Zyphron: without it a restored server does not work", name)
	}
	src, is := c.Sources, func(x string) bool { return x == name }
	src.Databases = slices.DeleteFunc(slices.Clone(src.Databases), func(d Database) bool { return d.Name == name })
	src.Paths, src.Volumes = slices.DeleteFunc(slices.Clone(src.Paths), is), slices.DeleteFunc(slices.Clone(src.Volumes), is)
	if len(src.Databases)+len(src.Paths)+len(src.Volumes) == len(c.Sources.Databases)+len(c.Sources.Paths)+len(c.Sources.Volumes) {
		return c, fmt.Errorf("%q is not backed up", name)
	}
	c.Sources = src
	return c, s.write(s.ManagedPath, c)
}

// own are the files Zyphron itself needs.
func (Config) own(managed string) []string {
	return []string{"/etc/zyphron", filepath.Dir(managed), "zyphron-caddy-data"}
}

var (
	anonymous = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// systemDirs are the machine's, not an app's: a container that mounts them
	// watches or manages the machine.
	systemDirs = regexp.MustCompile(`^/(bin|boot|dev|etc|lib|proc|root|run|sbin|sys|tmp|usr|var/lib/docker|var/lib/zyphron|var/log|var/run)?(/|$)`)
)

// files are the volumes and folders a container writes to.
func files(mounts []string) []string {
	var out []string
	for _, m := range mounts {
		src, rest, _ := strings.Cut(m, ":")
		if src == "" || strings.HasSuffix(rest, ":ro") || anonymous.MatchString(src) || strings.HasPrefix(src, "/") && systemDirs.MatchString(src) {
			continue
		}
		out = append(out, src)
	}
	return out
}

var notLabel = regexp.MustCompile(`[^a-z0-9]+`)

// found lists the Postgres databases, and the volumes and folders of other
// containers, that are in use on this machine and not in c. It goes by what the
// containers were started with. A database's own volume is not listed: files
// copied while it writes do not make a backup.
func (s *Scheduler) found(ctx context.Context, c Config) ([]Database, []string) {
	d, ok := s.Docker.(interface {
		List(ctx context.Context) ([]runtime.Observed, error)
		Inspect(ctx context.Context, ref string) (runtime.Inspected, error)
	})
	if !ok {
		return nil, nil
	}
	cs, err := d.List(ctx)
	if err != nil {
		s.Log.Warn("look for databases", "err", err)
		return nil, nil
	}
	taken := map[string]bool{"zyphron": true}
	covered := map[string]bool{}
	for _, db := range c.Sources.Databases {
		taken[db.Name], covered[db.Container] = true, true
	}
	slices.SortFunc(cs, func(a, b runtime.Observed) int { return strings.Compare(a.Name, b.Name) })
	var out []Database
	var loose, held []string // files of apps, and of databases
	for _, o := range cs {
		// Zyphron's own is always in, and a restore test is none.
		if !o.Running || o.Labels[runtime.LabelSystem] == "true" || o.Labels[runtime.LabelJob] == "true" {
			continue
		}
		name := o.Name
		if o.Labels[runtime.LabelManaged] == "true" {
			name = o.Labels[runtime.LabelService] // its containers' names change with every release
		}
		if name == "" {
			continue
		}
		in, err := d.Inspect(ctx, o.ID)
		if err != nil {
			continue
		}
		env := map[string]string{}
		for _, kv := range in.Env {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		if env["PGDATA"] == "" && env["POSTGRES_USER"] == "" && env["POSTGRES_DB"] == "" || !strings.Contains(o.Image, "postgres") && env["PG_MAJOR"] == "" {
			loose = append(loose, files(in.Mounts)...)
			continue
		}
		held = append(held, files(in.Mounts)...)
		if covered[name] {
			continue
		}
		db := Database{Container: name, User: env["POSTGRES_USER"], DB: env["POSTGRES_DB"], RestoreImage: o.Image}
		if strings.Contains(o.Image, "supabase/postgres") {
			db.User, db.DB = "supabase_admin", "postgres" // its superuser
		}
		if db.User == "" {
			db.User = "postgres"
		}
		if db.DB == "" {
			db.DB = db.User
		}
		label := strings.Trim(notLabel.ReplaceAllString(strings.ToLower(name), "-"), "-")
		label = strings.Trim(label[:min(len(label), 28)], "-")
		db.Name = label
		for n := 2; taken[db.Name]; n++ {
			db.Name = fmt.Sprintf("%s-%d", label, n)
		}
		taken[db.Name], covered[name] = true, true
		out = append(out, db)
	}
	slices.Sort(loose)
	loose = slices.DeleteFunc(slices.Compact(loose), func(f string) bool {
		if slices.Contains(held, f) || slices.Contains(c.Sources.Volumes, f) ||
			strings.HasPrefix(c.Target.Repo, "/") && strings.HasPrefix(f+"/", c.Target.Repo+"/") { // the backups themselves
			return true
		}
		return slices.ContainsFunc(c.Sources.Paths, func(p string) bool { return strings.HasPrefix(f+"/", p+"/") })
	})
	return out, loose
}

func names(list []Database, files []string) []string {
	out := []string{}
	for _, d := range list {
		out = append(out, d.Name)
	}
	return append(out, files...)
}
