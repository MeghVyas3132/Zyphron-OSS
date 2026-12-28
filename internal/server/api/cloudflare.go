package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
)

type skippedName struct {
	Name string `json:"name"`
	Why  string `json:"why"`
}

// cloudflareClient is Cloudflare, or dnsconn.ErrNotConnected.
func (s *server) cloudflareClient(ctx context.Context) (cloudflare.Client, error) {
	if s.dns == nil {
		return cloudflare.Client{}, dnsconn.ErrNotConnected
	}
	return s.dns.Client(ctx)
}

func (s *server) cloudflareStatus(w http.ResponseWriter, r *http.Request) {
	if s.dns == nil {
		writeJSON(w, http.StatusOK, dnsconn.Status{})
		return
	}
	st, err := s.dns.Status(r.Context())
	if err != nil {
		s.fail(w, "cloudflare", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// connectCloudflare takes a token, makes the wildcard record with it, and has
// the agent get the wildcard certificate.
func (s *server) connectCloudflare(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &b) {
		return
	}
	if s.dns == nil {
		writeError(w, http.StatusConflict, "this server cannot store a Cloudflare token")
		return
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	if err := s.dns.Connect(r.Context(), b.Token); err != nil {
		if errors.Is(err, dnsconn.ErrRefused) {
			writeError(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		s.fail(w, "connect cloudflare", err)
		return
	}
	if _, err := s.pub.publish(r.Context(), nil); err != nil {
		s.fail(w, "publish", fmt.Errorf("connected, plan not published: %w", err))
		return
	}
	s.audit(r, "cloudflare.connect", map[string]any{"domain": s.pub.base.Domain})
	s.cloudflareStatus(w, r)
}

func (s *server) disconnectCloudflare(w http.ResponseWriter, r *http.Request) {
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	err := dnsconn.ErrNotConnected
	if s.dns != nil {
		err = s.dns.Disconnect(r.Context())
	}
	if errors.Is(err, dnsconn.ErrNotConnected) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.fail(w, "disconnect cloudflare", err)
		return
	}
	if _, err := s.pub.publish(r.Context(), nil); err != nil {
		s.fail(w, "publish", fmt.Errorf("disconnected, plan not published: %w", err))
		return
	}
	s.audit(r, "cloudflare.disconnect", nil)
	w.WriteHeader(http.StatusNoContent)
}

// agentDNS hands the agent the provider's token for Caddy. It is asked for when
// the plan names a revision the agent does not have.
func (s *server) agentDNS(w http.ResponseWriter, r *http.Request) {
	if s.dns == nil {
		writeError(w, http.StatusNotFound, dnsconn.ErrNotConnected.Error())
		return
	}
	sec, err := s.dns.ForAgent(r.Context())
	if errors.Is(err, dnsconn.ErrNotConnected) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		s.fail(w, "agent dns", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, sec)
}

// makeRecord makes a custom domain's record when Cloudflare is connected and
// holds the domain. note says why it did not, when the owner should know.
func (s *server) makeRecord(ctx context.Context, project, label, host string) (made bool, note string) {
	cf, err := s.cloudflareClient(ctx)
	if err != nil {
		return false, ""
	}
	want := s.records(host, label)
	if on, err := s.domains.CloudflareOn(ctx, project); err == nil && on {
		for i := range want {
			want[i].Proxied = true
		}
	}
	if len(want) == 0 {
		return false, ""
	}
	_, err = cf.Ensure(ctx, host, want)
	switch {
	case err == nil:
		return true, ""
	case errors.Is(err, cloudflare.ErrNoRecord):
		return false, "" // its DNS is elsewhere, or the token does not cover it
	case errors.Is(err, cloudflare.ErrTaken):
		return false, err.Error() + ". Zyphron leaves records it did not make alone: change it yourself when you are ready to move"
	}
	s.log.Error("cloudflare record", "host", host, "err", err)
	return false, err.Error()
}

// records are the records that point host at this server.
func (s *server) records(host, label string) []cloudflare.Record {
	r := s.record(host, label)
	if r.Type == "CNAME" {
		return []cloudflare.Record{{Type: r.Type, Content: r.Value}}
	}
	return s.dns.Addresses()
}

// dropRecord removes host's record if Zyphron made it.
func (s *server) dropRecord(ctx context.Context, host string) {
	cf, err := s.cloudflareClient(ctx)
	if err != nil {
		return
	}
	if err := cf.RemoveOurs(ctx, host); err != nil {
		s.log.Error("remove the Cloudflare record", "host", host, "err", err)
	}
}

// ownNames are the names that stop answering when services gone of p go: their
// custom domains, and the project's own address with the whole project.
func (s *server) ownNames(ctx context.Context, p compile.Project, gone []compile.Service, whole bool) []string {
	var out []string
	if whole && s.pub.base.Domain != "" {
		out = append(out, s.pub.base.Host(p.Label()))
	}
	if s.domains == nil {
		return out
	}
	ds, err := s.domains.ListDomains(ctx, p.Name)
	if err != nil {
		s.log.Error("list domains", "err", err)
	}
	for _, d := range ds {
		if slices.ContainsFunc(gone, func(x compile.Service) bool { return x.Name == d.Service }) {
			out = append(out, d.Host)
		}
	}
	return out
}

// setCloudflare flips a project's Cloudflare switch: it sets proxied on every
// Cloudflare record of the project's names, then stores the switch (the DNS
// checks then accept Cloudflare's addresses, and Caddy takes client addresses
// from CF-Connecting-IP) and republishes. The project's own address is under the
// wildcard record, so it gets a record while it is proxied. Names whose DNS is
// elsewhere are listed as skipped.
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
	cf, err := s.cloudflareClient(r.Context())
	if errors.Is(err, dnsconn.ErrNotConnected) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		s.fail(w, "cloudflare", err)
		return
	}
	ds, err := s.domains.ListDomains(r.Context(), project)
	if err != nil {
		s.fail(w, "cloudflare", err)
		return
	}
	var names []string
	own := ""
	if s.pub.base.Domain != "" {
		own = s.pub.base.Host(s.label(r.Context(), project))
		names = append(names, own)
	}
	for _, d := range ds {
		names = append(names, d.Host)
	}
	changed, skipped := []string{}, []skippedName{}
	for _, n := range names {
		var err error
		if n == own {
			err = s.proxyOwn(r.Context(), cf, n, *b.Proxied)
		} else {
			err = cf.SetProxied(r.Context(), n, *b.Proxied)
		}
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

// proxyOwn switches the proxy for a name under the wildcard record.
func (s *server) proxyOwn(ctx context.Context, cf cloudflare.Client, host string, on bool) error {
	recs, err := cf.Records(ctx, host)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(recs, func(r cloudflare.Record) bool { return !r.Ours() }) {
		return cf.SetProxied(ctx, host, on)
	}
	if !on {
		return cf.RemoveOurs(ctx, host) // the wildcard record answers again
	}
	want := s.dns.Addresses()
	if len(want) == 0 {
		return fmt.Errorf("%w: this server does not know its public address", cloudflare.ErrNoRecord)
	}
	for i := range want {
		want[i].Proxied = true
	}
	_, err = cf.Ensure(ctx, host, want)
	return err
}
