package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
)

// Proxier turns Cloudflare's proxy on or off for a DNS name (cloudflare.Client).
type Proxier interface {
	SetProxied(ctx context.Context, name string, on bool) error
}

type skippedName struct {
	Name string `json:"name"`
	Why  string `json:"why"`
}

// setCloudflare flips a project's Cloudflare switch: it sets proxied on every
// Cloudflare record of the project's names, then stores the switch (the DNS
// checks then accept Cloudflare's addresses, and Caddy takes client addresses
// from CF-Connecting-IP) and republishes. Names with no Cloudflare record
// (DNS elsewhere, or a wildcard) are listed as skipped.
func (s *server) setCloudflare(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("p")
	var b struct {
		Proxied *bool `json:"proxied"`
	}
	if !decode(w, r, &b) {
		return
	}
	if b.Proxied == nil {
		writeError(w, http.StatusBadRequest, "proxied (true or false) is required")
		return
	}
	if _, err := s.domains.CloudflareOn(r.Context(), project); err != nil {
		s.fail(w, "cloudflare", err)
		return
	}
	if s.cloudflare == nil {
		writeError(w, http.StatusConflict, "no Cloudflare token: `zyphron dns set cloudflare --domain <domain> --token-file <file>` on the server host, then restart the server")
		return
	}
	ds, err := s.domains.ListDomains(r.Context(), project)
	if err != nil {
		s.fail(w, "cloudflare", err)
		return
	}
	var names []string
	if s.pub.base.Domain != "" {
		names = append(names, s.pub.base.Host(project))
	}
	for _, d := range ds {
		names = append(names, d.Host)
	}
	changed, skipped := []string{}, []skippedName{}
	for _, n := range names {
		err := s.cloudflare.SetProxied(r.Context(), n, *b.Proxied)
		switch {
		case errors.Is(err, cloudflare.ErrNoRecord):
			skipped = append(skipped, skippedName{Name: n, Why: err.Error()})
		case err != nil:
			writeError(w, http.StatusBadGateway, fmt.Sprintf("%s: %v (names already changed: %v)", n, err, changed))
			return
		default:
			changed = append(changed, n)
		}
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	if err := s.domains.SetCloudflare(r.Context(), project, *b.Proxied); err != nil {
		s.fail(w, "cloudflare", err)
		return
	}
	if _, err := s.pub.publish(r.Context(), nil); err != nil {
		s.fail(w, "publish", err)
		return
	}
	s.audit(r, "project.cloudflare", map[string]any{"project": project, "proxied": *b.Proxied, "changed": changed})
	writeJSON(w, http.StatusOK, map[string]any{"proxied": *b.Proxied, "changed": changed, "skipped": skipped})
}
