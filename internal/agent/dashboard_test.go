package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/proxy"
)

func TestDoorLeadsToTheServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Host", r.Host)
		_, _ = io.Copy(w, r.Body)
	}))
	defer srv.Close()
	dir, err := os.MkdirTemp("", "door") // t.TempDir is too long for a socket on macOS
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	d := &Door{Path: filepath.Join(dir, "server", "http.sock"), Log: slog.New(slog.DiscardHandler)}
	get := func() (string, error) {
		c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", d.Path)
		}}}
		resp, err := c.Post("http://zyphron.example/", "text/plain", strings.NewReader("hello"))
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return resp.Header.Get("X-Host") + " " + string(b), err
	}
	ctx, stop := context.WithCancel(t.Context())
	for range 2 { // every pass of the agent asks for it
		if err := d.Open(ctx, srv.URL); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := get(); err != nil || got != "zyphron.example hello" {
		t.Fatal(got, err)
	}
	if fi, err := os.Stat(d.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal("anyone on the host may use the socket:", fi.Mode(), err)
	}
	stop()

	// The next agent takes over what a killed one left.
	left, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "server", "left.sock")})
	if err != nil {
		t.Fatal(err)
	}
	left.SetUnlinkOnClose(false)
	_ = left.Close()
	d.Path = left.Addr().String()
	d = &Door{Path: d.Path, Log: d.Log}
	if err := d.Open(t.Context(), srv.URL); err != nil {
		t.Fatal(err)
	}
	if got, err := get(); err != nil || got != "zyphron.example hello" {
		t.Fatal(got, err)
	}
	if err := (&Door{Path: d.Path, Log: d.Log}).Open(t.Context(), "https://elsewhere.example"); err == nil {
		t.Fatal("a server that is not on plain HTTP was accepted")
	}
}

func TestDashboardRoute(t *testing.T) {
	r := dashboardRoute(plan.Dashboard{Host: "zyphron.example", WWW: true})
	if err := r.HTTP.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg, err := proxy.BuildConfig([]plan.Route{r}, func(string, int) string { return "unix//run/x.sock" }, proxy.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"dial":"unix//run/x.sock"`, `"www.zyphron.example"`, `"zyphron.example"`, "308", `"/v1/agent/*"`} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("no %s in %s", want, cfg)
		}
	}
	if r := dashboardRoute(plan.Dashboard{Host: "zyphron.example"}); r.HTTP == nil || len(r.HTTP.Redirects) != 0 || len(r.Hosts) != 1 {
		t.Fatalf("%+v", r)
	}
}
