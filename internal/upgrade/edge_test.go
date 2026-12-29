package upgrade

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestCaddyHosts(t *testing.T) {
	dir, err := os.MkdirTemp("", "zy") // a socket's path must be short
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sock := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { //nolint:gosec // a test
		_, _ = w.Write([]byte(`{"a":{"routes":[{"match":[{"host":["b.example","a.example"]}],
			"handle":[{"routes":[{"match":[{"host":["c.example","a.example"]}]}]}]},
			{"match":[{"host":["zyphron.example"]}],"handle":[{"handler":"subroute","routes":[{"handle":[{"handler":"reverse_proxy","upstreams":[{"dial":"unix//door"}]}]}]}]}]}}`))
	})}}
	srv.Start()
	defer srv.Close()
	got, own, err := CaddyHosts(sock, "unix//door")(t.Context())
	if err != nil || !slices.Equal(got, []string{"a.example", "b.example", "c.example", "zyphron.example"}) || !slices.Equal(own, []string{"zyphron.example"}) {
		t.Fatal(got, own, err)
	}
}

// Only what works now can tell whether the new Caddy does, and nothing that a
// shell or a list of words would read as something else.
func TestServing(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Host, "broken") {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	conf := &tls.Config{InsecureSkipVerify: true} //nolint:gosec // a test's certificate
	hosts := []string{"a.example", "broken.example", "*.example", "a.example", "x y", "", "$(id)"}
	if got := serving(t.Context(), srv.Listener.Addr().String(), hosts, conf); !slices.Equal(got, []string{"a.example"}) {
		t.Fatal(got)
	}
	if got := serving(t.Context(), srv.Listener.Addr().String(), hosts, nil); len(got) != 0 {
		t.Fatal("a certificate nobody trusts counts as working:", got)
	}
}

func TestEdgeLeavesCaddyAlone(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker: anything it starts fails
	for name, c := range map[string]struct{ image, tag string }{
		"same":     {"ghcr.io/x/zyphron-caddy:c1", "c1"},
		"own":      {"caddy:2-alpine", "c1"},
		"dev":      {"ghcr.io/x/zyphron-caddy:c1", ""},
		"replaced": {"ghcr.io/x/zyphron-caddy:c0", "c1"},
	} {
		dir := t.TempDir()
		system := filepath.Join(dir, "system.yaml")
		if err := os.WriteFile(system, []byte("containers:\n  - service: zyphron-caddy\n    image: "+c.image+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		e := &Edge{Dir: dir, System: system, Tag: c.tag, Log: slog.New(slog.DiscardHandler),
			Hosts: func(context.Context) ([]string, []string, error) { return nil, nil, errors.New("not asked") }}
		err := e.Update(t.Context())
		r, rerr := ReadEdge(dir)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if tried := name == "replaced"; (err != nil) != tried || r.Ended.IsZero() == tried {
			t.Errorf("%s: %v, %+v", name, err, r)
		}
	}
}

func TestImageSigner(t *testing.T) {
	re := regexp.MustCompile(imageSigner(DefaultBaseURL))
	for id, ok := range map[string]bool{
		"release.yml@refs/tags/v1.0.0": true, "main.yml@refs/heads/main": true,
		"main.yml@refs/heads/other": false, "ci.yml@refs/heads/main": false,
	} {
		if re.MatchString("https://github.com/MeghVyas3132/Zyphron-OSS/.github/workflows/"+id) != ok {
			t.Error(id)
		}
	}
}

// Like TestRealSignature, for the image that release came with.
func TestRealImageSignature(t *testing.T) {
	v := os.Getenv("ZYPHRON_TEST_RELEASE")
	if v == "" {
		t.Skip("ZYPHRON_TEST_RELEASE is not set")
	}
	cosign, done, err := Cosign(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	ref := "ghcr.io/meghvyas3132/zyphron-caddy:" + v
	if err := VerifyImage(cosign, DefaultBaseURL)(t.Context(), ref); err != nil {
		t.Fatal(err)
	}
	if VerifyImage(cosign, "https://github.com/some-one/else/releases/download")(t.Context(), ref) == nil {
		t.Fatal("accepted for another repository")
	}
	if VerifyImage(cosign, DefaultBaseURL)(t.Context(), "docker.io/library/caddy:2.11-alpine") == nil {
		t.Fatal("accepted an image nobody signed")
	}
}
