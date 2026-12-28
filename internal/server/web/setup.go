package web

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// setupStep is one thing a new install wants, with where to do it.
type setupStep struct {
	Name, Why, URL string
	Done           bool
}

type setupGuide struct {
	Steps []setupStep
	Done  int
}

// setupCookie remembers that the owner put the guide away.
const setupCookie = "zyphron_setup"

// guide is what is still to set up; nil once everything is, or it was put away.
func (h *handler) guide(r *http.Request, snap compile.Snapshot, hasGitHub, watched bool) *setupGuide {
	if h.cookie(r, setupCookie) != "" {
		return nil
	}
	ctx := r.Context()
	services := 0
	for _, p := range snap.Projects {
		services += len(p.Services) + len(p.Adopted)
	}
	var steps []setupStep
	add := func(name, why, url string, done bool) { steps = append(steps, setupStep{name, why, url, done}) }
	if h.DNS != nil {
		_, err := h.DNS.Client(ctx)
		add("Connect Cloudflare", "Every app gets an address of your domain and HTTPS by itself.", "/app/settings#cloudflare", err == nil)
	}
	if !h.Lite && h.GitHub != nil {
		add("Connect GitHub", "Pick a repository and it is online; every push deploys.", "/app/settings#github", hasGitHub)
	}
	add("Put an app online", "A new one, or bring in one that already runs on this server.", "/app/existing", services > 0)
	add("Set up backups", "If this server is lost, so is the data on it.", "/app/backups", h.backedUp(r))
	add("Get emails", "Hear of a problem without looking here. The settings file on the server takes a mail server and your address.", "/app/settings#install", h.MailTo != "")
	keys, err := h.DB.Passkeys(ctx)
	add("Add a second passkey", "One lost device must not lock you out.", "/app/settings#passkeys", err != nil || len(keys) > 1)
	add("Watch it from outside", "A server cannot say that it is down; zyphron watch on another machine can.", "/app/settings#install", watched)
	return guideOf(steps)
}

func guideOf(steps []setupStep) *setupGuide {
	g := &setupGuide{Steps: steps}
	for _, s := range steps {
		if s.Done {
			g.Done++
		}
	}
	if g.Done == len(steps) {
		return nil
	}
	return g
}

// backedUp asks the agent, and not again for a while: the overview is loaded
// with everything that happens.
func (h *handler) backedUp(r *http.Request) bool {
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	if h.backupSet || time.Since(h.backupAsked) < 30*time.Second {
		return h.backupSet
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var st plan.BackupStatus
	code, body := h.call(r.WithContext(ctx), http.MethodGet, "/v1/backups", nil)
	h.backupAsked = time.Now()
	h.backupSet = code == http.StatusOK && json.Unmarshal(body, &st) == nil && st.Set
	return h.backupSet
}
