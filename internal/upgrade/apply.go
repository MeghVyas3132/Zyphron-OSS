package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Steps of an update, in order. The last one begun is on disk before it begins,
// so an update that was cut off, by a crash or a power cut, is finished or
// taken back by the next run.
const (
	StepPrepare = "prepare" // download, check, back up, try: nothing has changed yet
	StepSwap    = "swap"    // the new binary takes the old one's place
	StepCheck   = "check"   // the services run it, and must prove themselves
	StepBack    = "back"    // the old binary returns
	StepDone    = "done"
	StepFailed  = "failed" // the old version runs, as before
)

// Journal is what an update has done so far.
type Journal struct {
	Build   Build     `json:"build"`
	From    string    `json:"from"`
	Step    string    `json:"step"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
	Why     string    `json:"why,omitempty"` // it failed
	// Touched: the new version was installed. One that failed after that is not
	// tried again by itself.
	Touched bool `json:"touched,omitempty"`
	// Tries counts how often the old version was put back and could not be
	// started.
	Tries int `json:"tries,omitempty"`
}

// Over reports whether nothing is left to do.
func (j Journal) Over() bool { return j.Step == "" || j.Step == StepDone || j.Step == StepFailed }

// ReadJournal reads the last update's; an empty one when there was none.
func ReadJournal(dir string) (Journal, error) {
	var j Journal
	b, err := os.ReadFile(filepath.Join(dir, "update.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	return j, json.Unmarshal(b, &j)
}

func (j Journal) write(dir string) error {
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "update.json"), b, 0o600)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the updater's own directories
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// Host is what an update does to the machine.
type Host interface {
	// Backup saves Zyphron's database before the new version changes it.
	Backup(ctx context.Context, version string) error
	// Try starts the server of the binary at path beside the running one, and
	// returns once it answered.
	Try(ctx context.Context, path, version string) error
	// Idle waits until a restart would cut nothing off.
	Idle(ctx context.Context) error
	// Restart makes the services run the installed binary.
	Restart(ctx context.Context) error
	// Proven waits until the agent and the server run version and work.
	Proven(ctx context.Context, version string) error
}

// Updater carries one update through. It runs in a process of its own, so that
// a new agent that does not work is not the one to notice.
type Updater struct {
	Upgrader *Upgrader
	Host     Host
	Dir      string // journal and download
	Patience time.Duration
	Log      *slog.Logger
}

// Run installs b, or, when an earlier run was cut off, ends that one first and
// leaves b for the next time.
func (u *Updater) Run(ctx context.Context, b Build) error {
	j, err := ReadJournal(u.Dir)
	if err != nil {
		return fmt.Errorf("the last update's record: %w", err)
	}
	if !j.Over() {
		return u.resume(ctx, j)
	}
	if b.Version == "" {
		return nil // only asked to clean up
	}
	j = Journal{Build: b, From: u.Upgrader.Current, Step: StepPrepare, Started: time.Now().UTC()}
	if err := j.write(u.Dir); err != nil {
		return err
	}
	return u.forward(ctx, j)
}

func (u *Updater) resume(ctx context.Context, j Journal) error {
	u.Log.Warn("an update was cut off", "version", j.Build.Version, "step", j.Step)
	switch j.Step {
	case StepPrepare: // nothing had changed
		return u.end(j, StepFailed, errors.New("it was cut off before anything changed"))
	case StepBack:
		if gone(u.old()) { // removed only once the old version runs again
			return u.end(j, StepFailed, errors.New(j.Why))
		}
		return u.back(ctx, j, errors.New(j.Why))
	case StepCheck:
		if gone(u.staged()) { // removed only once it had proved itself
			return u.end(j, StepDone, nil)
		}
	}
	// Swapped, or in the middle of it: the new version may well be fine.
	if err := u.install(j); err != nil {
		return u.back(ctx, j, err)
	}
	return u.check(ctx, j)
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

func (u *Updater) staged() string { return filepath.Join(u.Dir, "zyphron.new") }
func (u *Updater) old() string    { return filepath.Join(u.Dir, "zyphron.old") }

func (u *Updater) forward(ctx context.Context, j Journal) error {
	bin, err := u.Upgrader.Fetch(ctx, j.Build)
	if err != nil {
		return u.end(j, StepFailed, err)
	}
	if err := errors.Join(writeFile(u.staged(), bin, 0o755), copyExec(u.Upgrader.Binary, u.old())); err != nil {
		return u.end(j, StepFailed, err)
	}
	if err := u.Host.Backup(ctx, j.Build.Version); err != nil {
		return u.end(j, StepFailed, fmt.Errorf("back up Zyphron's database: %w", err))
	}
	if err := u.Host.Try(ctx, u.staged(), j.Build.Version); err != nil {
		return u.end(j, StepFailed, fmt.Errorf("the new version did not start beside the old one: %w", err))
	}
	if err := u.Host.Idle(ctx); err != nil {
		return u.end(j, StepFailed, err)
	}
	j.Step, j.Touched = StepSwap, true
	if err := j.write(u.Dir); err != nil {
		return err
	}
	if err := u.install(j); err != nil {
		return u.back(ctx, j, err)
	}
	return u.check(ctx, j)
}

// install puts the staged binary in place; again is harmless.
func (u *Updater) install(Journal) error { return copyExec(u.staged(), u.Upgrader.Binary) }

func (u *Updater) check(ctx context.Context, j Journal) error {
	j.Step = StepCheck
	if err := j.write(u.Dir); err != nil {
		return u.back(ctx, j, err)
	}
	pctx, cancel := context.WithTimeout(ctx, u.Patience)
	defer cancel()
	err := u.Host.Restart(pctx)
	if err == nil {
		err = u.Host.Proven(pctx, j.Build.Version)
	}
	if ctx.Err() != nil {
		return ctx.Err() // told to stop: the next run goes on from here
	}
	if err != nil {
		return u.back(ctx, j, err)
	}
	if err := copyExec(u.old(), u.Upgrader.Binary+".prev"); err != nil {
		u.Log.Warn("keep the previous version", "err", err)
	}
	return u.end(j, StepDone, nil)
}

// backTries is how often the services are restarted with the old version before
// systemd is left to go on alone.
const backTries = 3

func (u *Updater) back(ctx context.Context, j Journal, why error) error {
	u.Log.Error("the new version did not prove itself; going back", "version", j.Build.Version, "err", why)
	if j.Step != StepBack {
		j.Step, j.Why = StepBack, why.Error()
	}
	j.Tries++
	if err := j.write(u.Dir); err != nil {
		u.Log.Error("record the way back", "err", err)
	}
	if err := copyExec(u.old(), u.Upgrader.Binary); err != nil {
		return errors.Join(why, fmt.Errorf("put the old version back: %w", err))
	}
	rctx, cancel := context.WithTimeout(ctx, u.Patience)
	defer cancel()
	err := u.Host.Restart(rctx)
	if err != nil {
		err = fmt.Errorf("restart the old version: %w", err)
		if j.Tries < backTries && ctx.Err() == nil {
			return errors.Join(why, err)
		}
	} else if err = u.Host.Proven(rctx, j.From); err != nil {
		err = fmt.Errorf("the old version is back but has trouble too: %w", err)
	}
	if ctx.Err() != nil {
		return ctx.Err() // told to stop: the next run goes on from here
	}
	// The old version is in place. Trying again would only restart it, and cut
	// off whatever it does, for as long as an app of the owner's is broken.
	return u.end(j, StepFailed, errors.Join(why, err))
}

// end records the result first: without its files an update that is not over
// could go neither forward nor back.
func (u *Updater) end(j Journal, step string, why error) error {
	j.Step, j.Ended = step, time.Now().UTC()
	if why != nil {
		j.Why = why.Error()
	}
	if err := j.write(u.Dir); err != nil {
		return errors.Join(why, err)
	}
	for _, p := range []string{u.staged(), u.old()} {
		_ = os.Remove(p)
	}
	return why
}

func copyExec(from, to string) error {
	b, err := os.ReadFile(from) //nolint:gosec // the updater's own files
	if err != nil {
		return err
	}
	return writeFile(to, b, 0o755)
}

// writeFile replaces path in one step, on disk before it returns: after a power
// cut a file that was only written can come back empty.
func writeFile(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".zyphron-*")
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	err = errors.Join(werr, f.Chmod(mode), f.Sync(), f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return syncDir(dir)
}
