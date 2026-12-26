package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/backup"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/runtime"
)

// Backups run, and their failures are emailed, with the server down: it may
// be down because its database is. The event is queued for the feed too.
func TestAgentReportsBackupFailuresWithoutTheServer(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "backup.yaml")
	if err := os.WriteFile(config, []byte("target: {}\n"), 0o600); err != nil { // settings that cannot work
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	mailed := make(chan release.Event, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run(ctx, Config{ServerURL: "http://127.0.0.1:1", Token: "t", StatePath: filepath.Join(dir, "plan.json"), Runtime: runtime.NewFake(),
			Backups: &backup.Scheduler{ConfigPath: config, StatePath: filepath.Join(dir, "backup.json")},
			Mail: func(_ context.Context, e release.Event) error {
				mailed <- e
				return errors.New("one failed attempt leaves it to the server")
			}})
	}()
	select {
	case e := <-mailed:
		if e.Kind != backup.KindFailed || !strings.Contains(e.Message, "target.repo") {
			t.Fatalf("emailed %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no email about the failing backup")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if files, _ := filepath.Glob(filepath.Join(dir, "events", "*backup.failed*.json")); len(files) == 1 {
			b, _ := os.ReadFile(files[0])
			if strings.Contains(string(b), `"notified":true`) {
				t.Fatalf("an email that failed is marked sent: %s", b)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not queued for the server")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}

// The documented backup settings name the agent's directory, and a path that
// is missing fails the backup: it exists from the first start, before any plan.
func TestAgentCreatesItsDirectoryAtOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run(ctx, Config{ServerURL: "http://127.0.0.1:1", Token: "t", StatePath: filepath.Join(dir, "plan.json"), Runtime: runtime.NewFake()})
	}()
	defer func() { cancel(); <-done }()
	waitUntil(t, "the agent's directory", func() bool {
		fi, err := os.Stat(dir)
		return err == nil && fi.Mode().Perm() == 0o700
	})
}
