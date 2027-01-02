package backup

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// silent is storage that answers a number of commands and then none. restic
// tries each again for a quarter of an hour before it gives up.
type silent struct {
	fakeExec
	answers int
	dumps   int
}

func (*silent) HasImage(context.Context, string) (bool, error) { return true, nil }

func (s *silent) Exec(_ context.Context, _ string, cmd []string, _ io.Reader, stdout, _ io.Writer) (int, error) {
	if cmd[0] == "psql" {
		_, err := io.WriteString(stdout, "do $zyphron$ begin end $zyphron$;")
		return 0, err
	}
	s.dumps++
	_, err := io.WriteString(stdout, "create table t();\n")
	return 0, err
}

func (s *silent) RunJob(ctx context.Context, j runtime.Job, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	s.jobs = append(s.jobs, j.Cmd)
	if s.answers > 0 {
		s.answers--
		if stdin != nil {
			_, _ = io.Copy(io.Discard, stdin)
		}
		if slices.Contains(j.Cmd, "backup") {
			_, _ = io.WriteString(stdout, `{"message_type":"summary","snapshot_id":"abc"}`+"\n")
		}
		return 0, nil
	}
	_, _ = io.WriteString(stderr, "Load(<config/0000000000>, 0, 0) returned error, retrying after 1.5s: dial tcp 192.0.2.1:443: i/o timeout\n")
	select {
	case <-ctx.Done():
		return -1, ctx.Err()
	case <-time.After(15 * time.Minute):
		return 1, nil
	}
}

// Storage that never answers is reported in minutes, whatever the number of
// databases, and no database is held open for it.
func TestSilentStorageIsReportedSoon(t *testing.T) {
	c := Config{Target: Target{Repo: "s3:https://192.0.2.1/b", PasswordFile: "/p"}, Sources: Sources{PostgresContainer: "pg", DBName: "d", DBUser: "u",
		Databases: []Database{{Name: "shop", Container: "s", DB: "shop", User: "u"}, {Name: "blog", Container: "b", DB: "blog", User: "u"}}, Volumes: []string{"uploads"}}}
	for name, tc := range map[string]struct {
		answers, dumps int
		within         time.Duration
	}{
		"from the start":     {0, 0, 6 * time.Minute},
		"after one database": {2, 1, 21 * time.Minute}, // restic's own quarter of an hour for the one under way
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, start := &silent{answers: tc.answers}, time.Now()
				_, err := RunAll(t.Context(), s, c)
				if took := time.Since(start); took > tc.within {
					t.Errorf("reported after %s", took)
				}
				if !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "i/o timeout") {
					t.Errorf("error %v", err)
				}
				if s.dumps != tc.dumps {
					t.Errorf("%d dumps, want %d", s.dumps, tc.dumps)
				}
			})
		})
	}
	t.Run("restore test", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			err := RestoreTest(t.Context(), &silent{}, c.Target, c.Sources.Databases)
			if took := time.Since(start); took > 6*time.Minute || !errors.Is(err, errNoAnswer) {
				t.Errorf("after %s: %v", took, err)
			}
		})
	})
}
