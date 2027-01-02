// Package backup takes encrypted, off-server backups with restic and proves
// they restore.
package backup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// ResticImage is the pinned restic image backups run in.
const ResticImage = "restic/restic:0.18.1"

// Snapshot tags.
const (
	TagDatabase = "zyphron-db"
	TagFiles    = "zyphron-files"
	// tagPartial is on files snapshots that miss what could not be read. They
	// have their own retention, and are never the latest.
	tagPartial = "zyphron-files-incomplete"
	// tagAhead is on snapshots dated later than now: the clock was wrong when
	// they were made, or is now.
	tagAhead = "zyphron-dated-ahead"
)

const (
	dumpName     = "zyphron.sql"
	passwordPath = "/run/secrets/restic-password" //nolint:gosec // a mount path, not a credential
	localRepo    = "/repo"
)

// Target is a restic repository: a local path, or any restic URL such as
// s3:https://host/bucket or sftp:user@host:/path, with the credentials it needs
// in Env.
type Target struct {
	Repo         string            `yaml:"repo"`
	PasswordFile string            `yaml:"password_file"`
	Env          map[string]string `yaml:"env"`
	User         string            `yaml:"user"` // uid:gid restic runs as; empty = root
}

// Snapshot is one restic snapshot.
type Snapshot struct {
	ID    string   `json:"id"`
	Short string   `json:"short_id"`
	Time  string   `json:"time"`
	Tags  []string `json:"tags"`
	Paths []string `json:"paths"`
	Host  string   `json:"hostname"`
}

// ahead reports whether s is dated later than now.
func (s Snapshot) ahead(now time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, s.Time)
	return err == nil && at.After(now)
}

func (t Target) job(args ...string) runtime.Job {
	// With --json restic says how far it is 60 times a second.
	env := map[string]string{"RESTIC_PASSWORD_FILE": passwordPath, "RESTIC_PROGRESS_FPS": "0.1"}
	for k, v := range t.Env {
		env[k] = v
	}
	binds := []string{t.PasswordFile + ":" + passwordPath + ":ro"}
	if strings.HasPrefix(t.Repo, "/") {
		env["RESTIC_REPOSITORY"] = localRepo
		binds = append(binds, t.Repo+":"+localRepo)
	} else {
		env["RESTIC_REPOSITORY"] = t.Repo
	}
	return runtime.Job{Image: ResticImage, Cmd: append([]string{"--no-cache"}, args...), Env: env, Binds: binds, User: t.User,
		CPUShares: 256} // yields to live apps
}

var errNoRepository = errors.New("there are no backups there") // restic's exit 10

// restic runs one restic command and returns its stdout.
func restic(ctx context.Context, d runtime.Execer, t Target, stdin io.Reader, args ...string) ([]byte, error) {
	var out, errb bytes.Buffer
	code, err := d.RunJob(ctx, t.job(args...), stdin, &out, &errb)
	if err != nil {
		// restic tries again for a quarter of an hour; when time ran out before,
		// its last line says what it was waiting for.
		if said := errb.String(); errors.Is(err, context.DeadlineExceeded) && strings.TrimSpace(said) != "" {
			_, why, _ := strings.Cut(lastLine(said), "retrying after ")
			if _, rest, ok := strings.Cut(why, ": "); ok {
				return nil, fmt.Errorf("restic %s: no success in time: %s: %w", args[0], rest, err)
			}
		}
		if strings.TrimSpace(errb.String()) != "" {
			return nil, fmt.Errorf("restic %s: %s: %w", args[0], lastLine(errb.String()), err)
		}
		return nil, fmt.Errorf("restic %s: %w", args[0], err)
	}
	if code == 10 {
		return nil, fmt.Errorf("restic %s: %w: %s", args[0], errNoRepository, lastLine(errb.String()))
	}
	if code != 0 {
		return out.Bytes(), fmt.Errorf("restic %s: exit %d: %s", args[0], code, lastLine(errb.String()))
	}
	return out.Bytes(), nil
}

// answerTimeout is how long storage may stay silent. Storage that works answers
// in seconds, and a router that restarts is back within minutes.
const answerTimeout = 5 * time.Minute

var errNoAnswer = errors.New("the backup storage does not answer")

// answers asks the storage for the repository's settings. restic tries each
// command again for a quarter of an hour: without asking first, a backup of many
// sources to silent storage would take hours to fail. Only silence is an error
// here; anything else that is wrong, the command that follows says itself.
func answers(ctx context.Context, d runtime.Execer, t Target) error {
	actx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	_, err := restic(actx, d, t, nil, "cat", "config", "--no-lock")
	if err == nil || ctx.Err() != nil || !errors.Is(actx.Err(), context.DeadlineExceeded) {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", errNoAnswer, err)
}

// Init creates the repository. It is safe to call on an existing repository.
func Init(ctx context.Context, d runtime.Execer, t Target) error {
	if err := ensureImage(ctx, d, ResticImage); err != nil {
		return err
	}
	if strings.HasPrefix(t.Repo, "/") {
		// Create it ourselves: a missing bind-mount source would be created by Docker as root.
		// The agent itself may write to few places, and leaves the rest to Docker.
		if err := os.MkdirAll(t.Repo, 0o700); err != nil && !errors.Is(err, syscall.EROFS) && !errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("create repository directory: %w", err)
		}
	}
	// Only where there is none: a wrong password or refused key is the answer.
	_, err := restic(ctx, d, t, nil, "cat", "config")
	if errors.Is(err, errNoRepository) {
		_, err = restic(ctx, d, t, nil, "init")
	}
	return err
}

// Snapshots lists the repository's snapshots.
func Snapshots(ctx context.Context, d runtime.Execer, t Target) ([]Snapshot, error) {
	if err := ensureImage(ctx, d, ResticImage); err != nil { // cleaning may have removed it
		return nil, err
	}
	out, err := restic(ctx, d, t, nil, "snapshots", "--json")
	if err != nil {
		return nil, err
	}
	var s []Snapshot
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, fmt.Errorf("restic snapshots: decode: %w", err)
	}
	return s, nil
}

// summaryID finds the snapshot id in `restic backup --json` output.
func summaryID(out []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var m struct {
			Type string `json:"message_type"`
			ID   string `json:"snapshot_id"`
		}
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.Type == "summary" {
			return m.ID
		}
	}
	return ""
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	var j struct{ Message string } // with --json its errors are JSON too
	if json.Unmarshal([]byte(last), &j) == nil && j.Message != "" {
		last, _, _ = strings.Cut(j.Message, "\n")
	}
	return last
}

func srcPath(p string) string { return path.Join("/src", p) }
