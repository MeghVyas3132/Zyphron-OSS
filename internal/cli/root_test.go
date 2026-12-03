package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/version"
)

func TestVersionCommandPrintsVersion(t *testing.T) {
	root := NewRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"version"})

	if err := root.Execute(); err != nil {
		t.Fatalf("execute: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "zyphron") || !strings.Contains(got, version.Version) {
		t.Fatalf("version output %q does not contain zyphron and %q", got, version.Version)
	}
}
