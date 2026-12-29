package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// Feed event kinds of previews.
const (
	KindPreviewEvicted = "preview.evicted"
	KindPreviewClosed  = "preview.closed"
)

// previewMemoryMB is every preview's memory limit.
const previewMemoryMB = 256

// Preview deploys a pull request's image as the preview of req's service and
// returns its URL (pipeline.Runner.Preview). The preview copies the
// service's port, health path and env (with env's overrides) and never runs
// the release command; a project keeps compile.PreviewLimit previews, the
// oldest beyond them is removed.
func (r Releaser) Preview(ctx context.Context, req pipeline.Request, image string, env map[string]string) (url, release string, err error) {
	s := r.s
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	// A run cancelled meanwhile (its pull request closed) deploys nothing.
	if err := ctx.Err(); err != nil {
		return "", "", fmt.Errorf("run cancelled: %w", err)
	}
	snap, err := s.model.Snapshot(ctx)
	if err != nil {
		return "", "", err
	}
	parent, ok := findService(snap, req.Project, req.Service)
	if !ok || parent.PreviewPR != 0 {
		return "", "", fmt.Errorf("service %s/%s: %w", req.Project, req.Service, compile.ErrNotFound)
	}
	if req.PR <= 0 {
		return "", "", errors.New("a preview needs a pull request number")
	}
	host := compile.PreviewHost(projectOf(snap, req.Project), *parent, req.PR, s.pub.base)
	if label, _, _ := strings.Cut(host, "."); len(label) > 63 {
		return "", "", fmt.Errorf("preview host %s is longer than a DNS label allows; shorten the project or service name", host)
	}
	// Only zyphron.yaml's preview env: anyone who can open a pull request in
	// the repository runs code here, without the deploy branch's review, so
	// production's env (its secrets) never reaches a preview.
	merged := maps.Clone(env)
	name := compile.PreviewName(parent.Name, req.PR)
	pv := compile.Service{Name: name, PreviewPR: req.PR, PreviewOf: parent.Name, Port: parent.Port, Replicas: 1,
		Strategy: plan.StrategyBlueGreen, Env: merged, MemoryMB: previewMemoryMB, CPUs: parent.CPUs, HealthPath: parent.HealthPath,
		Command: parent.Command} // never its volumes, networks or cron: a preview must not reach production data
	if err := s.model.PutService(ctx, req.Project, pv); err != nil {
		return "", "", err
	}
	if snap, err = s.model.Snapshot(ctx); err != nil {
		return "", "", err
	}
	for _, old := range compile.PreviewsToEvict(projectOf(snap, req.Project), compile.PreviewLimit) {
		if err := s.model.DeleteService(ctx, req.Project, old); err != nil {
			return "", "", err
		}
		s.previewGone(ctx, req.Project, old, KindPreviewEvicted,
			fmt.Sprintf("preview %s removed: a project keeps %d previews and a newer pull request needed room", old, compile.PreviewLimit))
	}
	rel, rev, err := s.startRelease(ctx, releaseReq{project: req.Project, service: name, image: image, replace: true, auto: true})
	if err != nil {
		return "", "", err
	}
	if err := s.store.Audit(ctx, "pipeline", "preview.deploy",
		map[string]any{"project": req.Project, "service": name, "release": rel, "image": image, "revision": rev}); err != nil {
		s.log.Error("audit", "err", err)
	}
	return "https://" + host, rel, nil
}

// ClosePR removes the preview of l's service for pull request pr, if there
// is one (github.PRCloser). GitHub stops waiting after ten seconds; the teardown
// goes on.
func (r Releaser) ClosePR(ctx context.Context, l github.Link, pr int) error {
	ctx = context.WithoutCancel(ctx)
	s := r.s
	// Stop its runs first: a run past its build would otherwise deploy a
	// preview of a closed pull request (Preview refuses a cancelled run).
	if s.runs != nil {
		s.runs.CancelPR(l.Project, l.Service, pr)
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	name := compile.PreviewName(l.Service, pr)
	err := s.model.DeleteService(ctx, l.Project, name)
	if errors.Is(err, compile.ErrNotFound) {
		// No preview (previews off, or it never started), but its runs may
		// have pushed images.
		if s.previewGoneHook != nil {
			go s.previewGoneHook(ctx, l.Project, name)
		}
		return nil
	}
	if err == nil {
		_, err = s.pub.publish(ctx, nil)
	}
	if err != nil {
		return fmt.Errorf("remove preview %s/%s: %w", l.Project, name, err)
	}
	s.previewGone(ctx, l.Project, name, KindPreviewClosed, fmt.Sprintf("preview %s removed: pull request #%d was closed", name, pr))
	return nil
}

// previewGone records a removed preview in the feed and frees its images.
func (s *server) previewGone(ctx context.Context, project, name, kind, msg string) {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	ev := release.Event{ID: "preview-" + hex.EncodeToString(b), Service: project + "-" + name, Kind: kind, Message: msg, At: time.Now().UTC()}
	if _, err := s.store.RecordEvents(context.WithoutCancel(ctx), []release.Event{ev}); err != nil {
		s.log.Error("feed", "err", err)
	}
	if s.previewGoneHook != nil {
		go s.previewGoneHook(context.WithoutCancel(ctx), project, name)
	}
}

func projectOf(snap compile.Snapshot, name string) compile.Project {
	for _, p := range snap.Projects {
		if p.Name == name {
			return p
		}
	}
	return compile.Project{Name: name}
}
