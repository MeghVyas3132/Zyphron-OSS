package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// fakeRegistry holds repo -> tag -> digest and implements the calls Retain makes.
type fakeRegistry struct {
	mu      sync.Mutex
	tags    map[string]map[string]string
	deleted []string
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(p, "/tags/list"):
		repo := strings.TrimSuffix(p, "/tags/list")
		if f.tags[repo] == nil {
			http.Error(w, `{"errors":[{"code":"NAME_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		var tags []string
		for t := range f.tags[repo] {
			tags = append(tags, t)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": tags})
	case strings.Contains(p, "/manifests/"):
		repo, ref, _ := strings.Cut(p, "/manifests/")
		if r.Method == http.MethodHead {
			d, ok := f.tags[repo][ref]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") {
				w.WriteHeader(http.StatusNotAcceptable)
				return
			}
			w.Header().Set("Docker-Content-Digest", d)
			return
		}
		if r.Method == http.MethodDelete {
			if !strings.HasPrefix(ref, "sha256:") {
				http.Error(w, "delete by digest", http.StatusBadRequest)
				return
			}
			for t, d := range f.tags[repo] {
				if d == ref {
					delete(f.tags[repo], t)
					f.deleted = append(f.deleted, repo+":"+t)
				}
			}
			w.WriteHeader(http.StatusAccepted)
		}
	default:
		http.NotFound(w, r)
	}
}

func rec(id, image, status string, age time.Duration) compile.ReleaseRecord {
	return compile.ReleaseRecord{ID: id, Image: image, Status: status, CreatedAt: time.Now().Add(-age)}
}

func TestRetainKeepsNewestFiveAndRunning(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {}}}
	var recs []compile.ReleaseRecord
	for i := range 8 { // c0 newest .. c7 oldest, all promoted
		tag := string(rune('a' + i))
		f.tags["demo/web"][tag] = "sha256:" + tag
		recs = append(recs, rec("r"+tag, "127.0.0.1:5000/demo/web:"+tag, "promoted", time.Duration(i)*time.Hour))
	}
	f.tags["demo/web"]["z"] = "sha256:z" // the release in progress, built long ago
	recs = append(recs, rec("rz", "127.0.0.1:5000/demo/web:z", "releasing", 99*time.Hour))
	f.tags["demo/web"]["y"] = "sha256:y" // rolled back: not kept
	recs = append(recs, rec("ry", "127.0.0.1:5000/demo/web:y", "rolled_back", 30*time.Minute))
	recs = append(recs, rec("rx", "ghcr.io/other/web:1", "promoted", 10*time.Minute)) // not ours: ignored

	srv := httptest.NewServer(f)
	defer srv.Close()
	c := Client{Base: srv.URL}
	keep := KeepTags(recs, "demo/web", 5)
	if err := Retain(context.Background(), c, "demo/web", keep); err != nil {
		t.Fatal(err)
	}
	slices.Sort(f.deleted)
	if want := []string{"demo/web:f", "demo/web:g", "demo/web:h", "demo/web:y"}; !slices.Equal(f.deleted, want) {
		t.Fatalf("deleted %v, want %v", f.deleted, want)
	}
	if err := Retain(context.Background(), c, "never/pushed", keep); err != nil {
		t.Fatalf("a repo with no images is not an error: %v", err)
	}
}

func TestRetainNeverDeletesPreviousStable(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {"new": "sha256:1", "prev": "sha256:2", "old": "sha256:3"}}}
	recs := []compile.ReleaseRecord{
		rec("r1", "127.0.0.1:5000/demo/web:new", "promoted", time.Minute),
		rec("r2", "127.0.0.1:5000/demo/web:prev", "promoted", time.Hour),
		rec("r3", "127.0.0.1:5000/demo/web:old", "promoted", 2*time.Hour),
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	// Even when the owner keeps only one release, the previous stable stays for rollback.
	if err := Retain(context.Background(), Client{Base: srv.URL}, "demo/web", KeepTags(recs, "demo/web", 1)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.deleted, []string{"demo/web:old"}) {
		t.Fatalf("deleted %v", f.deleted)
	}
}

func TestRetainSkipsDigestSharedWithKeptTag(t *testing.T) {
	// A rebuild of the same content gets a new tag but the same digest; deleting
	// the old tag by digest would delete the kept one too.
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {"kept": "sha256:same", "stale": "sha256:same"}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	if err := Retain(context.Background(), Client{Base: srv.URL}, "demo/web", map[string]bool{"kept": true}); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v: the kept tag shares that digest", f.deleted)
	}
}

type fakeModel struct {
	recs   map[string][]compile.ReleaseRecord
	policy map[string]*plan.ReleasePolicy // by service name
	active map[string][]string            // project/service (#pull request) -> unfinished run ids
	snap   *compile.Snapshot
}

func (f fakeModel) ActiveRuns(_ context.Context, p, s string, pr int) ([]string, error) {
	if pr != 0 {
		s = fmt.Sprintf("%s#%d", s, pr)
	}
	return f.active[p+"/"+s], nil
}

func (f fakeModel) Snapshot(context.Context) (compile.Snapshot, error) {
	if f.snap != nil {
		return *f.snap, nil
	}
	return compile.Snapshot{Projects: []compile.Project{{Name: "demo", Services: []compile.Service{
		{Name: "web", Policy: f.policy["web"]}, {Name: "api", Policy: f.policy["api"]}}}}}, nil
}

func (f fakeModel) Releases(_ context.Context, p, s string) ([]compile.ReleaseRecord, error) {
	return f.recs[p+"/"+s], nil
}

func TestRetainAllWalksEveryService(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{
		"demo/web": {"w1": "sha256:w1", "w2": "sha256:w2", "w3": "sha256:w3"},
		"demo/api": {"a1": "sha256:a1"},
	}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	m := fakeModel{recs: map[string][]compile.ReleaseRecord{
		"demo/web": {rec("r3", "127.0.0.1:5000/demo/web:w3", "promoted", time.Minute), rec("r2", "127.0.0.1:5000/demo/web:w2", "promoted", time.Hour),
			rec("r1", "127.0.0.1:5000/demo/web:w1", "promoted", 2*time.Hour)},
		"demo/api": {rec("ra", "127.0.0.1:5000/demo/api:a1", "promoted", time.Hour)},
	}}
	if err := RetainAll(context.Background(), Client{Base: srv.URL}, m, 2); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.deleted, []string{"demo/web:w1"}) {
		t.Fatalf("deleted %v", f.deleted)
	}
}

// A run pushes its image (tagged with the run id) before it creates the
// release naming it: retention in between keeps it.
func TestRetainAllKeepsImagesOfUnfinishedRuns(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {"w1": "sha256:w1", "w2": "sha256:w2", "run9": "sha256:r9"}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	m := fakeModel{recs: map[string][]compile.ReleaseRecord{
		"demo/web": {rec("r2", "127.0.0.1:5000/demo/web:w2", "promoted", time.Minute), rec("r1", "127.0.0.1:5000/demo/web:w1", "promoted", time.Hour)},
	}, active: map[string][]string{"demo/web": {"run9"}}}
	if err := RetainAll(context.Background(), Client{Base: srv.URL}, m, 2); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v", f.deleted)
	}
}

// A service's keep_releases overrides the server's default.
func TestRetainAllUsesTheServicePolicy(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {"w1": "sha256:w1", "w2": "sha256:w2", "w3": "sha256:w3"}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	pol := plan.DefaultReleasePolicy()
	pol.KeepReleases = 3
	m := fakeModel{recs: map[string][]compile.ReleaseRecord{
		"demo/web": {rec("r3", "127.0.0.1:5000/demo/web:w3", "promoted", time.Minute), rec("r2", "127.0.0.1:5000/demo/web:w2", "promoted", time.Hour),
			rec("r1", "127.0.0.1:5000/demo/web:w1", "promoted", 2*time.Hour)},
	}, policy: map[string]*plan.ReleasePolicy{"web": &pol}}
	if err := RetainAll(context.Background(), Client{Base: srv.URL}, m, 2); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("deleted %v although the service keeps 3", f.deleted)
	}
}

// Pipeline releases name their image by digest (host/repo@sha256:...), not by
// the run's tag: those images are kept by digest.
func TestRetainKeepsPipelineImagesByDigest(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {"p1": "sha256:1", "p2": "sha256:2", "p3": "sha256:3"}}}
	recs := []compile.ReleaseRecord{
		rec("r1", "127.0.0.1:5000/demo/web@sha256:1", "promoted", time.Hour),
		rec("r2", "127.0.0.1:5000/demo/web@sha256:2", "promoted", time.Minute),
		rec("r3", "127.0.0.1:5000/demo/web@sha256:3", "rolled_back", 30*time.Second),
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	if err := Retain(context.Background(), Client{Base: srv.URL}, "demo/web", KeepTags(recs, "demo/web", 5)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.deleted, []string{"demo/web:p3"}) {
		t.Fatalf("deleted %v, want only the rolled back image", f.deleted)
	}
}

// The registry has several names (--registry, --pull-registry, what an owner
// typed): a release's image is matched by repository, whatever host it names,
// so a different spelling never makes retention delete everything.
func TestKeepTagsIgnoresTheRegistryHostSpelling(t *testing.T) {
	recs := []compile.ReleaseRecord{
		rec("r2", "localhost:5000/demo/web:w2", "promoted", time.Minute),
		rec("r1", "zyphron-registry:5000/demo/web@sha256:1", "promoted", time.Hour),
		rec("rx", "127.0.0.1:5000/demo/webx:w9", "promoted", time.Second), // another repository
	}
	keep := KeepTags(recs, "demo/web", 5)
	if !keep["w2"] || !keep["sha256:1"] || keep["w9"] || len(keep) != 2 {
		t.Fatalf("keep = %v", keep)
	}
}

// Deploying one commit again and again must not push the version before it out:
// it is what a rollback needs.
func TestKeepTagsCountsImagesNotReleases(t *testing.T) {
	recs := []compile.ReleaseRecord{rec("r0", "127.0.0.1:5000/demo/web@sha256:old", "promoted", time.Hour)}
	for i := range 5 {
		recs = append(recs, rec(fmt.Sprintf("r%d", i+1), "127.0.0.1:5000/demo/web@sha256:new", "promoted", time.Duration(i)*time.Minute))
	}
	if keep := KeepTags(recs, "demo/web", 5); !keep["sha256:new"] || !keep["sha256:old"] {
		t.Fatalf("keep = %v", keep)
	}
}

// The running version stays although a hundred failed releases came after it
// (the list of releases ends there), and so does a preview's image its run has
// pushed but not released yet.
func TestRetainAllKeepsWhatRunsAndWhatPreviewsBuild(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {"run1": "sha256:1"}, "demo/pr4-web": {"run2": "sha256:2", "run3": "sha256:3"}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	m := fakeModel{active: map[string][]string{"demo/web#4": {"run3"}}, snap: &compile.Snapshot{Projects: []compile.Project{{Name: "demo", Services: []compile.Service{
		{Name: "web", Stable: &compile.Release{Image: "127.0.0.1:5000/demo/web@sha256:1"}},
		{Name: "pr4-web", PreviewPR: 4, PreviewOf: "web"}}}}}}
	if err := RetainAll(context.Background(), Client{Base: srv.URL}, m, 2); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.deleted, []string{"demo/pr4-web:run2"}) {
		t.Fatalf("deleted %v", f.deleted)
	}
}

// endingRun is a model whose run ends between two questions: the first sees it
// active, the next its release.
type endingRun struct {
	fakeModel
	ended bool
}

func (e *endingRun) ActiveRuns(context.Context, string, string, int) ([]string, error) {
	defer func() { e.ended = true }()
	return map[bool][]string{false: {"run9"}}[e.ended], nil
}

func (e *endingRun) Releases(context.Context, string, string) ([]compile.ReleaseRecord, error) {
	defer func() { e.ended = true }()
	return map[bool][]compile.ReleaseRecord{true: {rec("r9", "127.0.0.1:5000/demo/web@sha256:9", "releasing", 0)}}[e.ended], nil
}

func TestRetainAllKeepsTheImageOfARunThatEndsMeanwhile(t *testing.T) {
	f := &fakeRegistry{tags: map[string]map[string]string{"demo/web": {"run9": "sha256:9"}}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	m := &endingRun{fakeModel: fakeModel{snap: &compile.Snapshot{Projects: []compile.Project{{Name: "demo", Services: []compile.Service{{Name: "web"}}}}}}}
	if err := RetainAll(context.Background(), Client{Base: srv.URL}, m, 2); err != nil || len(f.deleted) != 0 {
		t.Fatalf("deleted %v, %v", f.deleted, err)
	}
}
