package upgrade

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestOnlyThePinnedCosignIsUsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("something else")) }))
	defer srv.Close()
	dir := t.TempDir()
	if _, _, err := fetchCosign(t.Context(), srv.URL, cosignSums["arm64"], dir); err == nil {
		t.Fatal("accepted another program")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatal("kept it", left)
	}
}

func TestSigner(t *testing.T) {
	fork := "https://github.com/some-one/fork/releases/download"
	id := func(repo, by string) string { return "https://github.com/" + repo + "/.github/workflows/" + by }
	for _, c := range []struct {
		base, dir, id string
		ok            bool
	}{
		{fork, "v1.0.0", id("some-one/fork", "release.yml@refs/tags/v1.0.0"), true},
		{fork, "v1.0.0", id("MeghVyas3132/Zyphron-OSS", "release.yml@refs/tags/v1.0.0"), false},
		{fork, "v1.0.0", id("some-one/fork", "main.yml@refs/heads/main"), false},
		{fork, mainDir, id("some-one/fork", "main.yml@refs/heads/main"), true},
		{fork, mainDir, id("some-one/fork", "main.yml@refs/heads/main2"), false},
		{fork, mainDir, id("some-one/fork", "ci.yml@refs/heads/main"), false},
		{"https://mirror.example", "v1.0.0", id("MeghVyas3132/Zyphron-OSS", "release.yml@refs/tags/v1.0.0"), true},
	} {
		if got := regexp.MustCompile(signer(c.base, Build{Dir: c.dir})).MatchString(c.id); got != c.ok {
			t.Errorf("%s %s signed by %s: %v", c.base, c.dir, c.id, got)
		}
	}
}

// With the real cosign and a real release. ZYPHRON_TEST_RELEASE is its version;
// CI sets it on Linux.
func TestRealSignature(t *testing.T) {
	v := os.Getenv("ZYPHRON_TEST_RELEASE")
	if v == "" {
		t.Skip("ZYPHRON_TEST_RELEASE is not set")
	}
	cosign, done, err := Cosign(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	b := Build{Version: v, Dir: "v" + v}
	u := &Upgrader{BaseURL: DefaultBaseURL, RequireSignature: true, Verify: VerifyWith(cosign, DefaultBaseURL)}
	bin, err := u.Fetch(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t.TempDir(), "zyphron"), bin, 0o600); err != nil {
		t.Fatal(err)
	}
	u.Verify = VerifyWith(cosign, "https://github.com/some-one/fork/releases/download")
	if _, err := u.Fetch(t.Context(), b); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatal("accepted another repository's signature: ", err)
	}
}
