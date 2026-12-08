package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// The release URL and the signature requirement are the install's, from its
// settings file: a flag can require a signature, never waive it.
func TestUpgradeSettingsFromInstall(t *testing.T) {
	env := filepath.Join(t.TempDir(), "zyphron.env")
	if err := os.WriteFile(env, []byte("ZYPHRON_PROFILE=full\nZYPHRON_RELEASE_URL=https://mirror.example/rel\nZYPHRON_REQUIRE_SIGNATURE=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZYPHRON_RELEASE_URL", "https://evil.example")
	t.Setenv("ZYPHRON_REQUIRE_SIGNATURE", "")
	s, err := upgradeSettings(env, false)
	if err != nil || s.releaseURL != "https://mirror.example/rel" || !s.requireSig {
		t.Fatalf("%+v, %v", s, err)
	}
	s, err = upgradeSettings(filepath.Join(t.TempDir(), "none.env"), true)
	if err != nil || s.releaseURL != "https://github.com/MeghVyas3132/Zyphron-OSS/releases/download" || !s.requireSig {
		t.Fatalf("defaults: %+v, %v", s, err)
	}
}
