// Package registry talks to the local image registry (zot) over the OCI
// distribution API: listing tags and deleting old images (retention).
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// Client is a registry endpoint, e.g. http://127.0.0.1:5000.
type Client struct {
	Base string
	HTTP *http.Client
}

var errNotFound = errors.New("not found")

const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"

func (c Client) do(ctx context.Context, method, path string, hdr map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Base, "/")+"/v2/"+path, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registry %s %s: %w", method, path, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, errNotFound
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("registry %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	return resp, nil
}

// Tags lists repo's tags; a repo with no images has none.
func (c Client) Tags(ctx context.Context, repo string) ([]string, error) {
	resp, err := c.do(ctx, http.MethodGet, repo+"/tags/list", nil)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return out.Tags, nil
}

// Digest resolves a tag to its manifest digest.
func (c Client) Digest(ctx context.Context, repo, tag string) (string, error) {
	resp, err := c.do(ctx, http.MethodHead, repo+"/manifests/"+tag, map[string]string{"Accept": manifestTypes})
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	d := resp.Header.Get("Docker-Content-Digest")
	if d == "" {
		return "", fmt.Errorf("registry: no digest for %s:%s", repo, tag)
	}
	return d, nil
}

// DeleteDigest deletes a manifest (and with it every tag pointing at it).
func (c Client) DeleteDigest(ctx context.Context, repo, digest string) error {
	resp, err := c.do(ctx, http.MethodDelete, repo+"/manifests/"+digest, nil)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// KeepTags returns what to keep of repo: the images of releases in progress and
// the newest keep that were promoted, never fewer than two so the previous
// stable stays available for rollback. An image released again counts once. A
// release names its image by tag
// (host/repo:tag) or, from a pipeline, by digest (host/repo@sha256:...); the
// map holds tags and digests. The registry host is not compared: the same
// registry has several names, and a mismatch would keep nothing.
func KeepTags(recs []compile.ReleaseRecord, repo string, keep int) map[string]bool {
	ours := slices.DeleteFunc(slices.Clone(recs), func(r compile.ReleaseRecord) bool {
		_, ok := imageTag(r.Image, repo)
		return !ok
	})
	slices.SortStableFunc(ours, func(a, b compile.ReleaseRecord) int { return b.CreatedAt.Compare(a.CreatedAt) })
	out := map[string]bool{}
	promoted := 0
	for _, r := range ours {
		tag, _ := imageTag(r.Image, repo)
		switch {
		case r.Status == "releasing":
			out[tag] = true
		case r.Status == "promoted" && !out[tag] && promoted < max(keep, 2):
			out[tag] = true
			promoted++
		}
	}
	return out
}

// imageTag returns the tag or digest of image when it is in repo, on any host.
func imageTag(image, repo string) (string, bool) {
	if host, rest, ok := strings.Cut(image, "/"); ok && (strings.ContainsAny(host, ".:") || host == "localhost") {
		image = rest
	}
	for _, sep := range []string{":", "@"} {
		if t, ok := strings.CutPrefix(image, repo+sep); ok && t != "" {
			return t, true
		}
	}
	return "", false
}

// Retain deletes repo's tags not in keep (by tag or digest). A tag sharing its digest with a kept
// tag stays (deleting by digest would remove the kept one too). The registry's
// garbage collector frees the blobs later.
func Retain(ctx context.Context, c Client, repo string, keep map[string]bool) error {
	tags, err := c.Tags(ctx, repo)
	if err != nil {
		return err
	}
	return retain(ctx, c, repo, tags, keep)
}

func retain(ctx context.Context, c Client, repo string, tags []string, keep map[string]bool) error {
	keptDigests := map[string]bool{}
	digests := map[string]string{}
	for _, t := range tags {
		d, err := c.Digest(ctx, repo, t)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		digests[t] = d
		if keep[t] || keep[d] {
			keptDigests[d] = true
		}
	}
	var errs []error
	deleted := map[string]bool{}
	for t, d := range digests {
		if keep[t] || keptDigests[d] || deleted[d] {
			continue
		}
		if err := c.DeleteDigest(ctx, repo, d); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted[d] = true
	}
	return errors.Join(errs...)
}

// ZotImage is the registry image the system plan runs.
const ZotImage = "ghcr.io/project-zot/zot:v2.1.23"

// Model is what RetainAll reads from the server's store.
type Model interface {
	Snapshot(ctx context.Context) (compile.Snapshot, error)
	Releases(ctx context.Context, project, service string) ([]compile.ReleaseRecord, error)
	// ActiveRuns lists the service's unfinished pipeline runs, of pull request pr
	// or (0) of production: their images (tagged with the run id) may be pushed
	// before any release names them.
	ActiveRuns(ctx context.Context, project, service string, pr int) ([]string, error)
}

// RetainAll applies retention to every service's repository
// (<project>/<service>), keeping the service's keep_releases
// promoted releases, or keep when its policy does not say.
func RetainAll(ctx context.Context, c Client, m Model, keep int) error {
	snap, err := m.Snapshot(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			repo, n := p.Name+"/"+s.Name, keep
			if s.Policy != nil && s.Policy.KeepReleases > 0 {
				n = s.Policy.KeepReleases
			}
			// The order matters: a tag that is there now belongs to a run that is
			// still active in the next answer, or to a release in the last one.
			tags, err := c.Tags(ctx, repo)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			builds := s.Name
			if s.PreviewPR != 0 {
				builds = s.PreviewOf
			}
			runs, err := m.ActiveRuns(ctx, p.Name, builds, s.PreviewPR)
			if err != nil {
				errs = append(errs, err)
				continue // never delete without knowing what runs are about to release
			}
			recs, err := m.Releases(ctx, p.Name, s.Name)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			keepTags := KeepTags(recs, repo, n)
			for _, id := range runs {
				keepTags[id] = true
			}
			// What runs is kept also when it is older than the releases listed.
			for _, r := range []*compile.Release{s.Stable, s.Candidate} {
				if r != nil {
					if tag, ok := imageTag(r.Image, repo); ok {
						keepTags[tag] = true
					}
				}
			}
			if err := retain(ctx, c, repo, tags, keepTags); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", repo, err))
			}
		}
	}
	return errors.Join(errs...)
}
