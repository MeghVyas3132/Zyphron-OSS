package backup

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// store is a Docker that runs restic, with some volumes and folders missing.
type store struct {
	runtime.Execer // not used
	gone           []string
	code           int // of a backup
	said           string
	jobs           []runtime.Job
}

func (s *store) Pull(context.Context, string) error { return nil }
func (s *store) HasVolume(_ context.Context, v string) (bool, error) {
	return !slices.Contains(s.gone, v), nil
}

func (s *store) RunJob(_ context.Context, j runtime.Job, _ io.Reader, stdout, stderr io.Writer) (int, error) {
	for _, m := range j.Mounts {
		if slices.Contains(s.gone, m.Source) {
			return -1, fmt.Errorf(`create job x: Error response from daemon: invalid mount config for type "bind": bind source path does not exist: %s`, m.Source)
		}
	}
	s.jobs = append(s.jobs, j)
	if !slices.Contains(j.Cmd, "backup") {
		return 0, nil
	}
	_, _ = io.WriteString(stdout, `{"message_type":"summary","snapshot_id":"abc123"}`+"\n")
	_, _ = io.WriteString(stderr, s.said)
	return s.code, nil
}

func (s *store) ran() string {
	var out []string
	for _, j := range s.jobs {
		out = append(out, strings.Join(j.Cmd, " "))
	}
	return strings.Join(out, "\n")
}

// An app that was removed with its volume must not cost the others, and
// Zyphron's own keys, their backup.
func TestMissingFilesDoNotStopTheOthers(t *testing.T) {
	s := &store{gone: []string{"gone", "/srv/gone"}}
	err := backupFiles(t.Context(), s, Target{Repo: "s3:x"}, Sources{Paths: []string{"/srv/gone", "/etc/zyphron"}, Volumes: []string{"zyphron-caddy-data", "gone"}})
	if err == nil || !strings.Contains(err.Error(), "volume gone") || !strings.Contains(err.Error(), "/srv/gone") {
		t.Fatalf("the missing ones are not named: %v", err)
	}
	if len(s.jobs) != 1 || !strings.Contains(s.ran(), "/src/etc/zyphron /volumes/zyphron-caddy-data") || strings.Contains(s.ran(), "gone") {
		t.Fatalf("ran %s", s.ran())
	}
	none := &store{gone: []string{"gone"}}
	if err := backupFiles(t.Context(), none, Target{}, Sources{Volumes: []string{"gone"}}); err == nil || len(none.jobs) != 0 {
		t.Fatalf("%v, ran %s", err, none.ran())
	}
}

// restic keeps a snapshot without the files it could not read. It must not
// count as a good one, which the retention would remove for it.
func TestIncompleteFilesSnapshotIsMarked(t *testing.T) {
	s := &store{code: 3, said: `{"message_type":"exit_error","code":3,"message":"Warning: at least one source file could not be read"}`}
	err := backupFiles(t.Context(), s, Target{Repo: "s3:x"}, Sources{Paths: []string{"/srv"}})
	if err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatal(err)
	}
	if !strings.Contains(s.ran(), "tag --retry-lock 1m --set "+tagPartial+" abc123") {
		t.Fatalf("ran %s", s.ran())
	}
}

// A backup folder inside a folder that is backed up is left out of it.
func TestBackupsAreNotBackedUpIntoThemselves(t *testing.T) {
	s := &store{}
	if err := backupFiles(t.Context(), s, Target{Repo: "/mnt/back[1]"}, Sources{Paths: []string{"/mnt"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.ran(), `--exclude /src/mnt/back\[1]`) {
		t.Fatalf("ran %s", s.ran())
	}
}

func TestFoundLeavesTheBackupsOut(t *testing.T) {
	m := newMachine()
	m.mnt["web"] = []string{"/mnt/backups:/a", "/mnt/backups/x:/b", "/mnt/backups2:/c"}
	s := &Scheduler{Docker: m}
	s.defaults()
	if _, files := s.found(t.Context(), Config{Target: Target{Repo: "/mnt/backups"}}); strings.Join(files, " ") != "/mnt/backups2" {
		t.Fatal(files)
	}
}

// snapshots is a repository with these snapshots, oldest first.
type snapshots struct {
	store
	list string
}

func (s *snapshots) RunJob(ctx context.Context, j runtime.Job, in io.Reader, stdout, stderr io.Writer) (int, error) {
	if slices.Contains(j.Cmd, "snapshots") {
		_, err := io.WriteString(stdout, s.list)
		return 0, err
	}
	return s.store.RunJob(ctx, j, in, stdout, stderr)
}

func TestRestoreFilesTakesACompleteSnapshot(t *testing.T) {
	s := &snapshots{list: `[{"id":"whole1","tags":["zyphron-files"]},{"id":"part2","tags":["zyphron-files-incomplete"]}]`}
	if err := RestoreFiles(t.Context(), s, Target{Repo: "s3:x"}, "", t.TempDir()); err != nil || !strings.Contains(s.ran(), "restore whole1") {
		t.Fatalf("%v, ran %s", err, s.ran())
	}
	if err := RestoreFiles(t.Context(), s, Target{Repo: "s3:x"}, "part2", t.TempDir()); err != nil || !strings.Contains(s.ran(), "restore part2") {
		t.Fatalf("%v, ran %s", err, s.ran())
	}
	s.list = `[{"id":"part2","tags":["zyphron-files-incomplete"]}]`
	if err := RestoreFiles(t.Context(), s, Target{Repo: "s3:x"}, "", t.TempDir()); err == nil || !strings.Contains(err.Error(), "--snapshot part2") {
		t.Fatal(err)
	}
}
