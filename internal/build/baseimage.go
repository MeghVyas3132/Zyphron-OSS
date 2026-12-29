package build

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

// CheckArch fails when a base image of spec's Dockerfile has no linux/<arch>
// variant, before a build spends minutes finding out.
func (b Builder) CheckArch(ctx context.Context, spec Spec) error {
	arch := b.arch()
	for _, ref := range baseImages(spec.Dockerfile) {
		archs, err := b.platforms(ctx, ref)
		if errors.Is(err, errNotPublic) {
			continue // a registry on a private address: BuildKit pulls it, or says why not
		}
		if err != nil {
			return fmt.Errorf("base image %s: %w", ref, err)
		}
		found := false
		for _, a := range archs {
			if a == arch {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("base image %s has no linux/%s variant (it has %s)", ref, arch, strings.Join(archs, ", "))
		}
	}
	return nil
}

func (b Builder) arch() string {
	if b.Arch != "" {
		return b.Arch
	}
	return runtime.GOARCH
}

// instructions are a Dockerfile's instructions, each a lowercase name and its
// arguments without flags, read by BuildKit's own parser: a line of a heredoc
// or of a continued RUN is not an instruction. Nil when it cannot be read: the
// build then says why.
func instructions(dockerfile []byte) [][]string {
	res, err := parser.Parse(bytes.NewReader(dockerfile))
	if err != nil {
		return nil
	}
	var out [][]string
	for _, n := range res.AST.Children {
		in := []string{strings.ToLower(n.Value)}
		for a := n.Next; a != nil; a = a.Next {
			in = append(in, a.Value)
		}
		out = append(out, in)
	}
	return out
}

// baseImages lists the external images a Dockerfile starts from: not scratch,
// not earlier stages, not refs built from ARGs.
func baseImages(dockerfile []byte) []string {
	stages := map[string]bool{}
	var out []string
	for _, in := range instructions(dockerfile) {
		if in[0] != "from" || len(in) < 2 {
			continue
		}
		img := in[1]
		external := !strings.EqualFold(img, "scratch") && !stages[strings.ToLower(img)] && !strings.Contains(img, "$")
		if len(in) >= 4 && strings.EqualFold(in[2], "as") {
			stages[strings.ToLower(in[3])] = true
		}
		if external {
			out = append(out, img)
		}
	}
	return out
}

// exposedPort is the port the final stage exposes, itself or through the stage
// it starts from. When it exposes none (its base image may), the file's first is
// the best guess. 0: none.
func exposedPort(dockerfile []byte) int {
	stages := map[string]int{}
	first, port, own, name := 0, 0, false, ""
	for _, in := range instructions(dockerfile) {
		switch {
		case in[0] == "from" && len(in) >= 2:
			port, own, name = stages[strings.ToLower(in[1])], false, ""
			if len(in) >= 4 && strings.EqualFold(in[2], "as") {
				name = strings.ToLower(in[3])
			}
		case in[0] == "expose" && !own:
			for _, a := range in[1:] {
				if m := portRe.FindStringSubmatch(a); m != nil {
					port, _ = strconv.Atoi(m[1])
					first, own = cmp.Or(first, port), true
					break
				}
			}
		}
		stages[name] = port
	}
	return cmp.Or(port, first)
}

var portRe = regexp.MustCompile(`(?i)^(\d+)(-\d+)?(/tcp)?$`)

// imageRef is a parsed image reference.
type imageRef struct{ host, repo, ref string }

func parseRef(s string) imageRef {
	r := imageRef{host: "registry-1.docker.io", ref: "latest"}
	name, digest, _ := strings.Cut(s, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name, r.ref = name[:i], name[i+1:]
	}
	r.ref = cmp.Or(digest, r.ref) // image:tag@digest: the digest decides
	first, rest, ok := strings.Cut(name, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.host, name = first, rest
		if first == "docker.io" {
			r.host = "registry-1.docker.io"
		}
	}
	if r.host == "registry-1.docker.io" && !strings.Contains(name, "/") {
		name = "library/" + name
	}
	r.repo = name
	return r
}

func (r imageRef) base() string {
	h := strings.Split(r.host, ":")[0]
	if h == "localhost" || h == "127.0.0.1" || strings.HasPrefix(r.host, "[::1]") {
		return "http://" + r.host
	}
	return "https://" + r.host
}

const indexTypes = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// platforms returns the linux architectures an image is published for.
func (b Builder) platforms(ctx context.Context, s string) ([]string, error) {
	r := parseRef(s)
	var m struct {
		Manifests []struct {
			Platform struct{ OS, Architecture string } `json:"platform"`
		} `json:"manifests"`
		Config struct{ Digest string } `json:"config"`
	}
	if err := b.getJSON(ctx, r, "/manifests/"+r.ref, &m); err != nil {
		return nil, err
	}
	var archs []string
	if len(m.Manifests) > 0 {
		for _, e := range m.Manifests {
			if e.Platform.OS == "linux" && e.Platform.Architecture != "unknown" {
				archs = append(archs, e.Platform.Architecture)
			}
		}
		return archs, nil
	}
	var cfg struct{ Architecture, OS string }
	if err := b.getJSON(ctx, r, "/blobs/"+m.Config.Digest, &cfg); err != nil {
		return nil, err
	}
	return []string{cfg.Architecture}, nil
}

// errNotPublic is a connection the check refused: the address is not public.
var errNotPublic = errors.New("not a public address")

// publicAddr reports whether a is a public unicast address: not loopback,
// private, link-local (the cloud metadata service), CGNAT, multicast or
// unspecified.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !a.IsLoopback() && !a.IsLinkLocalUnicast() &&
		!netip.MustParsePrefix("100.64.0.0/10").Contains(a)
}

// publicClient connects only to public addresses. The FROM host, its token
// realm and any redirect are chosen by whoever pushes the Dockerfile, so the
// check runs on the address actually dialled, after DNS.
func publicClient() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil || !publicAddr(ap.Addr()) {
			return fmt.Errorf("%s: %w", address, errNotPublic)
		}
		return nil
	}}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy, t.DialContext = nil, d.DialContext
	return &http.Client{Timeout: 30 * time.Second, Transport: t}
}

func (b Builder) getJSON(ctx context.Context, r imageRef, path string, v any) error {
	hc := b.HTTP
	if hc == nil {
		hc = publicClient()
	}
	u := r.base() + "/v2/" + r.repo + path
	token := ""
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", indexTypes)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized && token == "" {
			if token, err = anonymousToken(ctx, hc, resp.Header.Get("WWW-Authenticate")); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("registry answered %s", resp.Status)
		}
		return json.Unmarshal(body, v)
	}
	return errors.New("registry refused the anonymous token")
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// anonymousToken answers a Bearer challenge without credentials (public images).
func anonymousToken(ctx context.Context, hc *http.Client, challenge string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", fmt.Errorf("registry wants %q authentication", challenge)
	}
	params := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	q := url.Values{}
	if params["service"] != "" {
		q.Set("service", params["service"])
	}
	if params["scope"] != "" {
		q.Set("scope", params["scope"])
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, params["realm"]+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", err
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	return t.Token, nil
}
