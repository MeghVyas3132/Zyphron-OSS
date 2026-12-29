package upgrade

import (
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Execer runs a command in a container.
type Execer interface {
	Exec(ctx context.Context, containerName string, cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

// Alive is what the agent writes after every pass over the host.
type Alive struct {
	Version string    `json:"version"`
	At      time.Time `json:"at"`
	Synced  time.Time `json:"synced"` // when the server last took its report
	Errors  []string  `json:"errors,omitempty"`
	Busy    string    `json:"busy,omitempty"` // what stopping it now would cut off
}

const (
	dbContainer = "zyphron-postgres"
	dbName      = "zyphron"
	tryDB       = "zyphron_update_try"
	keepDumps   = 3
	crashes     = 3
)

// errHopeless: more patience would only keep the dashboard away longer.
var errHopeless = errors.New("it does not run")

// Systemd is a server installed by install.sh: two systemd services and
// Zyphron's Postgres in a container.
type Systemd struct {
	Docker    Execer
	Dir       string // where dumps go
	AlivePath string
	Server    string // the server's URL
	TokenFile string // the agent's
	Password  string // file with the Postgres password
	Hold      time.Duration
	Patience  time.Duration // for builds, releases and backups to end
	Tick      time.Duration // how often it looks (tests)
	Log       *slog.Logger

	stopped map[string]int // times each service had stopped by itself before
}

func (h *Systemd) systemctl(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput() //nolint:gosec // fixed arguments
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, s)
	}
	return s, nil
}

// hasServer reports whether the server runs here as a service, and not as a
// project of its own.
func (h *Systemd) hasServer(ctx context.Context) bool {
	_, err := h.systemctl(ctx, "is-enabled", "--quiet", "zyphron-server")
	if err != nil {
		_, err = h.systemctl(ctx, "is-active", "--quiet", "zyphron-server")
	}
	return err == nil
}

func (h *Systemd) exec(ctx context.Context, in io.Reader, out io.Writer, cmd ...string) error {
	var errs strings.Builder
	if out == nil {
		out = io.Discard
	}
	code, err := h.Docker.Exec(ctx, dbContainer, cmd, in, out, &errs)
	if err == nil && code != 0 {
		err = fmt.Errorf("%s: exit %d: %s", cmd[0], code, strings.TrimSpace(errs.String()))
	}
	return err
}

func (h *Systemd) dump(version string) string {
	return filepath.Join(h.Dir, "before-"+version+".sql.gz")
}

// Backup dumps the database next to the updater. The newest few are kept.
func (h *Systemd) Backup(ctx context.Context, version string) (err error) {
	if !h.hasServer(ctx) {
		return nil
	}
	path := h.dump(version)
	f, err := os.OpenFile(path+".part", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // the updater's directory
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(path + ".part")
		}
	}()
	gz := gzip.NewWriter(f)
	derr := h.exec(ctx, nil, gz, "pg_dump", "-U", dbName, "-d", dbName)
	if err := errors.Join(derr, gz.Close(), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(path+".part", path); err != nil {
		return err
	}
	old, _ := filepath.Glob(filepath.Join(h.Dir, "before-*.sql.gz"))
	age := func(p string) time.Time {
		if fi, err := os.Stat(p); err == nil {
			return fi.ModTime()
		}
		return time.Time{}
	}
	slices.SortFunc(old, func(a, b string) int { return age(b).Compare(age(a)) })
	for _, p := range old[min(keepDumps, len(old)):] {
		_ = os.Remove(p)
	}
	return nil
}

// Try lets the new version change and read a copy of the database. What it
// cannot do there, it would have failed to do on the real one.
func (h *Systemd) Try(ctx context.Context, path, version string) error {
	out, err := exec.CommandContext(ctx, path, "version").CombinedOutput() //nolint:gosec // the staged binary, already verified
	if err != nil {
		return fmt.Errorf("it does not run here: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if !slices.Contains(strings.Fields(string(out)), version) {
		return fmt.Errorf("it says it is %q, not %s", strings.TrimSpace(string(out)), version)
	}
	if !h.hasServer(ctx) {
		return nil
	}
	drop := func(ctx context.Context) error {
		return h.exec(ctx, nil, nil, "dropdb", "-U", dbName, "--if-exists", "--force", tryDB)
	}
	if err := drop(ctx); err != nil {
		return err
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := drop(dctx); err != nil {
			h.Log.Warn("remove the copy of the database", "err", err)
		}
	}()
	if err := h.exec(ctx, nil, nil, "createdb", "-U", dbName, tryDB); err != nil {
		return err
	}
	f, err := os.Open(h.dump(version))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if err := h.exec(ctx, gz, nil, "psql", "-U", dbName, "-d", tryDB, "-q", "-v", "ON_ERROR_STOP=1"); err != nil {
		return fmt.Errorf("restore the backup into a copy: %w", err)
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(tctx, path, "server", "try", //nolint:gosec // the staged binary
		"--db", "postgres://"+dbName+"@127.0.0.1:5433/"+tryDB+"?sslmode=disable", "--db-password-file", h.Password)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("on a copy of the database: %w: %s", err, tail(string(out)))
	}
	return nil
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	return s[max(0, len(s)-600):]
}

// How long an agent may say nothing before the update goes on without it, and
// how long what it said last counts: the update may be what repairs it.
const (
	agentQuiet = 2 * time.Minute
	agentStale = 15 * time.Minute
)

// Idle waits until no build, release or backup runs: a restart of the server or
// the agent would cut it off. A server that does not answer is no reason to
// wait; the update may repair it.
func (h *Systemd) Idle(ctx context.Context) error {
	server := h.hasServer(ctx)
	start := time.Now()
	for {
		busy := h.agentBusy(start)
		if busy == "" && server {
			var st struct {
				Busy string `json:"busy"`
			}
			if err := h.get(ctx, "/v1/agent/busy", &st); err == nil {
				busy = st.Busy
			}
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case busy == "":
			return h.remember()
		case time.Since(start) > h.Patience:
			return fmt.Errorf("%s, and has for %s: tried again later", busy, h.Patience)
		}
		if err := pause(ctx, h.every(3*time.Second)); err != nil {
			return err
		}
	}
}

// agentBusy is what the agent says it is doing, in a pass after start: what it
// said before may be over, or not have begun yet.
func (h *Systemd) agentBusy(start time.Time) string {
	a, err := h.alive()
	switch {
	case err != nil:
		return ""
	case a.Busy != "" && time.Since(a.At) < agentStale:
		return a.Busy
	case a.At.Before(start) && time.Since(start) < agentQuiet:
		return "the agent is looking at the server"
	}
	return ""
}

// every is d, or Tick in tests.
func (h *Systemd) every(d time.Duration) time.Duration { return cmp.Or(h.Tick, d) }

func (h *Systemd) beforePath() string { return filepath.Join(h.Dir, "before.json") }

// remember writes down the trouble the old agent has. The new one, and after a
// power cut the next run, must not be blamed for it.
func (h *Systemd) remember() error {
	if h.Dir == "" {
		return nil
	}
	a, _ := h.alive() // one that says nothing has no trouble to remember
	b, err := json.Marshal(a.Errors)
	if err != nil {
		return err
	}
	return writeFile(h.beforePath(), b, 0o600)
}

func (h *Systemd) before() []string {
	var out []string
	if b, err := os.ReadFile(h.beforePath()); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	return out
}

// stops is how often systemd had to start unit again. A restart on purpose
// does not set it back.
func (h *Systemd) stops(ctx context.Context, unit string) int {
	out, err := h.systemctl(ctx, "show", "-p", "NRestarts", "--value", unit)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(out)
	return n
}

// Restart restarts the agent first: it understands the plans of an older
// server, not the other way round. Containers keep running.
func (h *Systemd) Restart(ctx context.Context) error {
	h.stopped = map[string]int{}
	for _, u := range []string{"zyphron-agent", "zyphron-server"} {
		h.stopped[u] = h.stops(ctx, u)
	}
	if _, err := h.systemctl(ctx, "restart", "zyphron-agent"); err != nil {
		return err
	}
	if !h.hasServer(ctx) {
		return nil
	}
	_, err := h.systemctl(ctx, "restart", "zyphron-server")
	return err
}

// Proven waits until both have run version without a restart, in touch with
// each other, for as long as Hold.
func (h *Systemd) Proven(ctx context.Context, version string) error {
	start := time.Now()
	var since time.Time
	var ids string
	var last error
	for {
		now, why := h.working(ctx, version, start)
		if ctx.Err() != nil && last != nil {
			return last // what it says now is only that time ran out
		}
		last = why
		switch {
		case errors.Is(why, errHopeless):
			return why
		case why != nil:
			since = time.Time{}
		case since.IsZero() || now != ids:
			since, ids = time.Now(), now
		case time.Since(since) >= h.Hold:
			return nil
		}
		if err := pause(ctx, h.every(2*time.Second)); err != nil {
			if why == nil {
				why = errors.New("it kept restarting")
			}
			return why
		}
	}
}

func (h *Systemd) alive() (Alive, error) {
	var a Alive
	b, err := os.ReadFile(h.AlivePath)
	if err != nil {
		return a, err
	}
	return a, json.Unmarshal(b, &a)
}

// working returns the ids of the running services.
func (h *Systemd) working(ctx context.Context, version string, start time.Time) (string, error) {
	server := h.hasServer(ctx)
	units := []string{"zyphron-agent"}
	if server {
		units = append(units, "zyphron-server")
	}
	ids := ""
	for _, u := range units {
		if n := h.stops(ctx, u) - h.stopped[u]; n >= crashes {
			return "", fmt.Errorf("%w: %s stopped %d times by itself", errHopeless, u, n)
		}
		if st, err := h.systemctl(ctx, "is-active", u); err != nil {
			return "", fmt.Errorf("%s does not stay up (%s)", u, st)
		}
		id, err := h.systemctl(ctx, "show", "-p", "InvocationID", "--value", u)
		if err != nil {
			return "", err
		}
		ids += id + " "
	}
	a, err := h.alive()
	switch {
	case err != nil:
		return "", fmt.Errorf("the agent says nothing: %w", err)
	case a.Version != version:
		return "", fmt.Errorf("the agent runs %s, not %s", a.Version, version)
	case a.At.Before(start):
		return "", errors.New("the agent has not looked at the server yet")
	}
	before := h.before()
	for _, e := range a.Errors {
		if !slices.Contains(before, e) {
			return "", fmt.Errorf("the agent has trouble with %s, which it had not before", e)
		}
	}
	if !server {
		return ids, nil
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := h.get(ctx, "/v1/version", &v); err != nil {
		return "", fmt.Errorf("the server: %w", err)
	}
	if v.Version != version {
		return "", fmt.Errorf("the server runs %s, not %s", v.Version, version)
	}
	if a.Synced.Before(start) {
		return "", errors.New("the agent does not reach the server")
	}
	return ids, nil
}

func (h *Systemd) get(ctx context.Context, path string, out any) error {
	tok, err := os.ReadFile(h.TokenFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(h.Server, "/")+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
