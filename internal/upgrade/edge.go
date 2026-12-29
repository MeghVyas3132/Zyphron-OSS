package upgrade

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	edgehandover "github.com/MeghVyas3132/Zyphron-OSS/deploy/edge-handover"
)

// EdgeResult is how replacing Caddy went, for the agent to report.
type EdgeResult struct {
	Image string    `json:"image"`
	OK    bool      `json:"ok"`
	Why   string    `json:"why,omitempty"`
	Ended time.Time `json:"ended"`
}

const edgeFile = "edge.json"

// ReadEdge reads the last one; an empty one when there was none.
func ReadEdge(dir string) (EdgeResult, error) {
	var r EdgeResult
	b, err := os.ReadFile(filepath.Join(dir, edgeFile))
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

// Edge replaces Zyphron's Caddy by the one this version was made with, without
// a visitor noticing.
type Edge struct {
	Dir    string
	System string // system.yaml
	Tag    string // of the image this version wants ("": a development build)
	// Verify checks the signature of an image given by digest. Nil: unsigned
	// ones are accepted, and one that is only on this server too.
	Verify func(ctx context.Context, ref string) error
	// Hosts are those Caddy has, and own the ones among them that the agent
	// answers: it is stopped while Caddy is replaced.
	Hosts func(ctx context.Context) (all, own []string, err error)
	Idle  func(ctx context.Context) error // waits until no deploy runs
	Log   *slog.Logger
}

var caddyLine = regexp.MustCompile(`(?m)^\s*image:\s*(\S+/zyphron-caddy):(\S+)`)

// Update does it when needed and writes down how it went.
func (e *Edge) Update(ctx context.Context) error {
	b, err := os.ReadFile(e.System)
	if err != nil {
		return err
	}
	m := caddyLine.FindSubmatch(b)
	if e.Tag == "" || m == nil {
		return nil // the owner runs a Caddy of their own
	}
	image := string(m[1]) + ":" + e.Tag
	if string(m[2]) == e.Tag && !e.unfinished(ctx) {
		return nil
	}
	err = e.replace(ctx, image)
	res := EdgeResult{Image: image, OK: err == nil, Ended: time.Now().UTC()}
	if err != nil {
		res.Why = err.Error()
	}
	raw, jerr := json.Marshal(res)
	return errors.Join(err, jerr, writeFile(filepath.Join(e.Dir, edgeFile), raw, 0o600))
}

// unfinished: the copy that serves in between is still there.
func (e *Edge) unfinished(ctx context.Context) bool {
	return exec.CommandContext(ctx, "docker", "inspect", "zyphron-caddy-handover").Run() == nil
}

func (e *Edge) replace(ctx context.Context, image string) error {
	pctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(pctx, "docker", "pull", "-q", image).CombinedOutput(); err != nil { //nolint:gosec // the image system.yaml names, with this version's tag
		if e.Verify != nil || exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil { //nolint:gosec // as above
			return fmt.Errorf("pull %s: %w: %s", image, err, tail(string(out)))
		}
	}
	if e.Verify != nil {
		out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "-f", "{{range .RepoDigests}}{{println .}}{{end}}", image).Output() //nolint:gosec // as above
		if err != nil {
			return err
		}
		repo, _, _ := strings.Cut(image, ":")
		digests := strings.Fields(string(out))
		i := slices.IndexFunc(digests, func(d string) bool { return strings.HasPrefix(d, repo+"@") })
		if i < 0 {
			return fmt.Errorf("%s has no digest to check", image)
		}
		if err := e.Verify(ctx, digests[i]); err != nil {
			return fmt.Errorf("signature of %s: %w", image, err)
		}
	}
	dir := filepath.Join(e.Dir, "edge")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	hosts, own, err := e.sites(ctx, filepath.Join(dir, "sites"))
	if err != nil {
		return err
	}
	if err := e.Idle(ctx); err != nil {
		return err
	}
	e.Log.Info("replacing Caddy", "image", image, "sites", hosts)
	replace := filepath.Join(dir, "replace.sh")
	if err := errors.Join(writeFile(replace, edgehandover.Replace, 0o700), writeFile(filepath.Join(dir, "handover.sh"), edgehandover.Handover, 0o700)); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "bash", replace, image) //nolint:gosec // our own script
	cmd.Env = append(os.Environ(), "CHECK_HOSTS="+strings.Join(hosts, " "), "AGENT_HOSTS="+strings.Join(own, " "), "SYSTEM="+e.System)
	out, err := cmd.CombinedOutput()
	e.Log.Info("the handover", "output", string(out))
	if err != nil {
		return errors.New(lastLine(string(out), err))
	}
	return nil
}

// sites are those the new Caddy has to serve. They are written down: a run that
// goes on where another was cut off may find no Caddy to ask.
func (e *Edge) sites(ctx context.Context, path string) (hosts, own []string, err error) {
	if e.unfinished(ctx) {
		if b, err := os.ReadFile(path); err == nil && len(strings.Fields(string(b))) > 0 { //nolint:gosec // the updater's own directory
			first, second, _ := strings.Cut(string(b), "\n")
			return strings.Fields(first), strings.Fields(second), nil
		}
	}
	all, own, err := e.Hosts(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("which sites Caddy has: %w", err)
	}
	hosts = Serving(ctx, "127.0.0.1", all)
	if len(hosts) == 0 {
		return nil, nil, errors.New("no site answers over https here, so nothing would show whether the new Caddy works; replace it by hand")
	}
	return hosts, own, writeFile(path, []byte(strings.Join(hosts, " ")+"\n"+strings.Join(own, " ")+"\n"), 0o600)
}

func lastLine(out string, err error) string {
	last := err.Error()
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		if s := strings.TrimSpace(sc.Text()); s != "" {
			last = s
		}
	}
	return strings.TrimPrefix(last, "replace: ")
}

// Serving are the hosts that answer over https at addr now, with a valid
// certificate and no server error: what the new Caddy must do as well.
func Serving(ctx context.Context, addr string, hosts []string) []string {
	return serving(ctx, net.JoinHostPort(addr, "443"), hosts, nil)
}

func serving(ctx context.Context, addr string, hosts []string, conf *tls.Config) []string {
	var out []string
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: conf,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", addr)
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	seen := map[string]bool{}
	for _, h := range hosts {
		if h == "" || strings.ContainsAny(h, "*{} /'\"$`\\") || seen[h] {
			continue
		}
		seen[h] = true
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+h+"/", nil)
		if err != nil {
			continue
		}
		resp, err := hc.Do(req)
		if err != nil {
			continue
		}
		_, _ = io.CopyN(io.Discard, resp.Body, 1)
		_ = resp.Body.Close()
		if resp.StatusCode < 500 {
			out = append(out, h)
		}
	}
	return out
}

// CaddyHosts reads the hosts Caddy has sites for from its admin socket, and
// which of them it sends to the socket door.
func CaddyHosts(socket, door string) func(context.Context) (all, own []string, err error) {
	return func(ctx context.Context) ([]string, []string, error) {
		hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "unix", socket)
			}}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://caddy/config/apps/http/servers", nil)
		if err != nil {
			return nil, nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		var conf any
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&conf); err != nil {
			return nil, nil, err
		}
		return hostsIn(conf), hostsTo(conf, door), nil
	}
}

// hostsTo collects the hosts of the routes that lead to door.
func hostsTo(v any, door string) []string {
	var out []string
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			out = append(out, hostsTo(x, door)...)
		}
	case map[string]any:
		if m, ok := v["match"]; ok && dials(v["handle"], door) {
			out = append(out, hostsIn(m)...)
		}
		for _, x := range v {
			out = append(out, hostsTo(x, door)...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// dials: some handler in v has door as an upstream.
func dials(v any, door string) bool {
	switch v := v.(type) {
	case []any:
		return slices.ContainsFunc(v, func(x any) bool { return dials(x, door) })
	case map[string]any:
		if d, ok := v["dial"].(string); ok && d == door {
			return true
		}
		for _, x := range v {
			if dials(x, door) {
				return true
			}
		}
	}
	return false
}

// hostsIn collects every host matcher of a Caddy configuration.
func hostsIn(v any) []string {
	var out []string
	switch v := v.(type) {
	case []any:
		for _, x := range v {
			out = append(out, hostsIn(x)...)
		}
	case map[string]any:
		for k, x := range v {
			if list, ok := x.([]any); ok && k == "host" {
				for _, h := range list {
					if s, ok := h.(string); ok {
						out = append(out, s)
					}
				}
				continue
			}
			out = append(out, hostsIn(x)...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func imageSigner(base string) string {
	return "(" + signer(base, Build{}) + ")|(" + signer(base, Build{Dir: mainDir}) + ")"
}

// VerifyImage checks the signature of an image one of the two publishing
// workflows made.
func VerifyImage(cosign, base string) func(ctx context.Context, ref string) error {
	return func(ctx context.Context, ref string) error {
		home, err := os.MkdirTemp("", "zyphron-verify-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(home) }()
		cmd := exec.CommandContext(ctx, cosign, "verify", ref, //nolint:gosec // cosign from PATH or pinned, fixed arguments
			"--certificate-identity-regexp", imageSigner(base),
			"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com")
		cmd.Env = append(os.Environ(), "HOME="+home)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("cosign: %w: %s", err, tail(string(out)))
		}
		return nil
	}
}
