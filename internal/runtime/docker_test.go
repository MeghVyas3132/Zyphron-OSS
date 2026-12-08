package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadEnvFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.env")
	if err := os.WriteFile(p, []byte("# token\nA=1\n\nB=x=y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := readEnvFile(p)
	if err != nil || env["A"] != "1" || env["B"] != "x=y" || len(env) != 2 {
		t.Fatalf("%v, %v", env, err)
	}
	if err := os.WriteFile(p, []byte("nonsense\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readEnvFile(p); err == nil {
		t.Fatal("a line without = accepted")
	}
}
