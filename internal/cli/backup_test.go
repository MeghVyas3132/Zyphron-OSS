package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupCommandsNeedAValidConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	for _, sub := range []string{"init", "run", "test"} {
		root := NewRoot()
		root.SetArgs([]string{"backup", sub, "--config", missing})
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "nope.yaml") {
			t.Fatalf("backup %s: want an error naming the config file, got %v", sub, err)
		}
	}
}
