package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupCommandsNeedAValidConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	for _, sub := range []string{"init", "run", "test", "list", "restore zyphron", "restore-files /tmp/x"} {
		root := NewRoot()
		root.SetArgs(append(append([]string{"backup"}, strings.Fields(sub)...), "--config", missing))
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "nope.yaml") {
			t.Fatalf("backup %s: want an error naming the config file, got %v", sub, err)
		}
	}
}
