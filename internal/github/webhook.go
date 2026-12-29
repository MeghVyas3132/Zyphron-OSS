package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/pipeline"
)

// maxWebhook is GitHub's own cap on a delivery's size.
const maxWebhook = 25 << 20

// bodyTime is how long a delivery's body may take to arrive: GitHub itself
// gives up after 10 seconds. A variable for tests.
var bodyTime = 10 * time.Second

// bodies are the deliveries read at once. Anybody can send one, and it is all
// in memory before its signature can be checked.
var bodies = make(chan struct{}, 2)

// Link is a service built from a repository's branch.
type Link struct {
	Project string `json:"project"`
	Service string `json:"service"`
	Repo    string `json:"repo"`   // owner/name
	Branch  string `json:"branch"` // the deploy branch
}

// WebhookStore is what the webhook needs from the database.
type WebhookStore interface {
	// FirstDelivery records a delivery id and reports whether it is new.
	FirstDelivery(ctx context.Context, id string) (bool, error)
	// ForgetDelivery drops a delivery id whose handling failed, so a
	// redelivery is acted on.
	ForgetDelivery(ctx context.Context, id string) error
	LinksForRepo(ctx context.Context, repo string) ([]Link, error)
	WebhookSecret(ctx context.Context) ([]byte, error)
}

// Starter starts pipeline runs (pipeline.Runner satisfies it).
type Starter interface {
	Start(ctx context.Context, req pipeline.Request) (string, error)
}

// PRCloser tears down what a pull request left (its preview).
type PRCloser interface {
	ClosePR(ctx context.Context, l Link, pr int) error
}

// Webhook receives GitHub's deliveries at /api/github/webhook.
type Webhook struct {
	Store WebhookStore
	Runs  Starter
	PRs   PRCloser // optional
	Log   *slog.Logger
}

func (h *Webhook) log() *slog.Logger {
	if h.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return h.Log
}

// ServeHTTP checks the signature, drops repeated deliveries and acts on
// push and pull_request events.
func (h *Webhook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, ok := h.signed(w, r)
	if !ok {
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if delivery == "" {
		http.Error(w, "no delivery id", http.StatusBadRequest)
		return
	}
	first, err := h.Store.FirstDelivery(r.Context(), delivery)
	if err != nil {
		h.log().Error("webhook delivery", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !first {
		w.WriteHeader(http.StatusOK) // a redelivery we already acted on
		return
	}
	var started int
	switch r.Header.Get("X-GitHub-Event") {
	case "push":
		started, err = h.push(r.Context(), body)
	case "pull_request":
		started, err = h.pullRequest(r.Context(), body)
	}
	if err != nil {
		h.log().Error("webhook", "event", r.Header.Get("X-GitHub-Event"), "delivery", delivery, "err", err)
		// A redelivery may start a run again for services this one did start:
		// a duplicate run of the same commit, rather than a lost one.
		if ferr := h.Store.ForgetDelivery(context.WithoutCancel(r.Context()), delivery); ferr != nil {
			h.log().Error("webhook: forget failed delivery", "delivery", delivery, "err", ferr)
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if started > 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// signed reads the body of a delivery GitHub signed. For any other it answers
// and reports false.
func (h *Webhook) signed(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	sig := r.Header.Get("X-Hub-Signature-256")
	if signature(sig) == nil {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return nil, false
	}
	secret, err := h.Store.WebhookSecret(r.Context())
	if err != nil || len(secret) == 0 {
		h.log().Error("webhook secret", "err", err)
		http.Error(w, "the GitHub App is not set up", http.StatusServiceUnavailable)
		return nil, false
	}
	select {
	case bodies <- struct{}{}:
		defer func() { <-bodies }()
	case <-time.After(bodyTime):
		http.Error(w, "too many deliveries at once", http.StatusServiceUnavailable)
		return nil, false
	case <-r.Context().Done():
		return nil, false
	}
	conn := http.NewResponseController(w)
	_ = conn.SetReadDeadline(time.Now().Add(bodyTime)) // a test's recorder has none
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhook))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "delivery larger than 25 MB", http.StatusRequestEntityTooLarge)
			return nil, false
		}
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return nil, false
	}
	_ = conn.SetReadDeadline(time.Time{}) // or it would end the request while it is handled
	if !ValidSignature(secret, body, sig) {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return nil, false
	}
	return body, true
}

// signature is the one in GitHub's X-Hub-Signature-256 header, nil if there is none.
func signature(header string) []byte {
	hexSig, ok := strings.CutPrefix(header, "sha256=")
	got, err := hex.DecodeString(hexSig)
	if !ok || err != nil || len(got) != sha256.Size {
		return nil
	}
	return got
}

// ValidSignature checks GitHub's X-Hub-Signature-256 header.
func ValidSignature(secret, body []byte, header string) bool {
	m := hmac.New(sha256.New, secret)
	m.Write(body)
	return hmac.Equal(signature(header), m.Sum(nil))
}

type repoRef struct {
	FullName string `json:"full_name"`
}

func (h *Webhook) push(ctx context.Context, body []byte) (int, error) {
	var ev struct {
		Ref          string  `json:"ref"`
		Before       string  `json:"before"`
		After        string  `json:"after"`
		Deleted      bool    `json:"deleted"`
		Forced       bool    `json:"forced"`
		Repository   repoRef `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return 0, fmt.Errorf("push payload: %w", err)
	}
	branch, isBranch := strings.CutPrefix(ev.Ref, "refs/heads/")
	if !isBranch || ev.Deleted || strings.Trim(ev.After, "0") == "" {
		return 0, nil
	}
	links, err := h.Store.LinksForRepo(ctx, ev.Repository.FullName)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, l := range links {
		if l.Branch != branch {
			continue
		}
		id, err := h.Runs.Start(ctx, pipeline.Request{Project: l.Project, Service: l.Service, Trigger: "push", Ref: ev.After,
			Branch: branch, Repo: ev.Repository.FullName, Installation: ev.Installation.ID, Before: ev.Before, Forced: ev.Forced})
		if errors.Is(err, pipeline.ErrSuperseded) {
			h.log().Info("push arrived after a newer one; nothing to run", "repo", ev.Repository.FullName, "branch", branch, "commit", ev.After)
			continue
		}
		if err != nil {
			return n, err
		}
		h.log().Info("push starts a run", "repo", ev.Repository.FullName, "branch", branch, "service", l.Project+"/"+l.Service, "run", id)
		n++
	}
	return n, nil
}

func (h *Webhook) pullRequest(ctx context.Context, body []byte) (int, error) {
	var ev struct {
		Action      string `json:"action"`
		Number      int    `json:"number"`
		PullRequest struct {
			Head struct {
				SHA  string  `json:"sha"`
				Repo repoRef `json:"repo"`
			} `json:"head"`
		} `json:"pull_request"`
		Repository   repoRef `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return 0, fmt.Errorf("pull_request payload: %w", err)
	}
	links, err := h.Store.LinksForRepo(ctx, ev.Repository.FullName)
	if err != nil {
		return 0, err
	}
	switch ev.Action {
	case "closed":
		if h.PRs != nil {
			var errs []error
			for _, l := range links {
				errs = append(errs, h.PRs.ClosePR(ctx, l, ev.Number))
			}
			return 0, errors.Join(errs...)
		}
		return 0, nil
	case "opened", "synchronize", "reopened":
	default:
		return 0, nil
	}
	// A pull request from a fork would run a stranger's code on this server.
	if !strings.EqualFold(ev.PullRequest.Head.Repo.FullName, ev.Repository.FullName) {
		h.log().Info("pull request from a fork ignored", "repo", ev.Repository.FullName, "pr", ev.Number,
			"from", ev.PullRequest.Head.Repo.FullName)
		return 0, nil
	}
	n := 0
	for _, l := range links {
		if _, err := h.Runs.Start(ctx, pipeline.Request{Project: l.Project, Service: l.Service, Trigger: "pr",
			Ref: ev.PullRequest.Head.SHA, Branch: fmt.Sprintf("pr-%d", ev.Number), PR: ev.Number,
			Repo: ev.Repository.FullName, Installation: ev.Installation.ID}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Head is the commit a branch is at.
func (a *App) Head(ctx context.Context, repo, branch string) (sha string, installation int64, err error) {
	inst, err := a.Installation(ctx, repo)
	if err != nil {
		return "", 0, err
	}
	tok, err := a.InstallationToken(ctx, inst)
	if err != nil {
		return "", 0, err
	}
	var out struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := a.do(ctx, http.MethodGet, "/repos/"+repo+"/git/ref/heads/"+(&url.URL{Path: branch}).EscapedPath(), "token "+tok, nil, &out); err != nil {
		return "", 0, fmt.Errorf("branch %s of %s: %w", branch, repo, err)
	}
	return out.Object.SHA, inst, nil
}

// Pushed is a linked service and the commit of the last push to its branch that
// was heard of.
type Pushed struct {
	Link
	SHA string
}

// CatchUp starts what pushes would have that GitHub could not deliver: it tries a
// webhook once, and the server may have been restarting. pushed lists the services
// that were deployed by a push before.
func (h *Webhook) CatchUp(ctx context.Context, a *App, pushed func(context.Context) ([]Pushed, error), wait time.Duration) error {
	behind := func() (map[Link]string, map[Link]int64, map[Link]string, error) {
		list, err := pushed(ctx)
		if err != nil {
			return nil, nil, nil, err
		}
		type branch struct{ repo, name string }
		heads, insts := map[branch]string{}, map[branch]int64{}
		at, inst, was := map[Link]string{}, map[Link]int64{}, map[Link]string{}
		for _, p := range list {
			b := branch{strings.ToLower(p.Repo), p.Branch}
			if _, ok := heads[b]; !ok {
				sha, i, err := a.Head(ctx, p.Repo, p.Branch)
				if err != nil {
					h.log().Warn("look for pushes that were missed", "repo", p.Repo, "err", err)
				}
				heads[b], insts[b] = sha, i
			}
			if sha := heads[b]; sha != "" && sha != p.SHA {
				at[p.Link], inst[p.Link], was[p.Link] = sha, insts[b], p.SHA
			}
		}
		return at, inst, was, nil
	}
	first, _, _, err := behind()
	if err != nil || len(first) == 0 {
		return err
	}
	// Its webhook may be on the way.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
	}
	at, inst, was, err := behind()
	if err != nil {
		return err
	}
	var errs []error
	for l, sha := range at {
		if first[l] != sha {
			continue // pushed just now
		}
		id, err := h.Runs.Start(ctx, pipeline.Request{Project: l.Project, Service: l.Service, Trigger: "push", Ref: sha,
			Branch: l.Branch, Repo: l.Repo, Installation: inst[l], Before: was[l], Forced: true})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		h.log().Info("a push was missed: its run starts now", "repo", l.Repo, "commit", sha, "service", l.Project+"/"+l.Service, "run", id)
	}
	return errors.Join(errs...)
}

// KeepUp catches up now and every quarter of an hour, until ctx ends.
func (h *Webhook) KeepUp(ctx context.Context, app func(context.Context) (*App, error), pushed func(context.Context) ([]Pushed, error)) {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for {
		if a, err := app(ctx); err == nil && a != nil {
			if err := h.CatchUp(ctx, a, pushed, time.Minute); err != nil && ctx.Err() == nil {
				h.log().Error("look for pushes that were missed", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
