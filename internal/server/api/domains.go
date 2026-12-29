package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/domains"
)

// DomainStore keeps custom domains (db.DB satisfies it).
type DomainStore interface {
	AddDomain(ctx context.Context, project, service, host string) error
	ListDomains(ctx context.Context, project string) ([]domains.Domain, error)
	RemoveDomain(ctx context.Context, project, host string) error
	SetCloudflare(ctx context.Context, project string, on bool) error
	CloudflareOn(ctx context.Context, project string) (bool, error)
	SetStatusPage(ctx context.Context, project string, on bool) error
}

type domainView struct {
	domains.Domain
	Record domains.Record `json:"record"`
	// Made: Zyphron made the record in Cloudflare. Note says why it did not.
	Made bool   `json:"record_made,omitempty"`
	Note string `json:"note,omitempty"`
}

// record is the DNS record the owner creates for host. Without a base domain
// (sslip.io quick start) there is no name to CNAME to: an address record.
// Behind Cloudflare it is an address record too: a CNAME from a zone Cloudflare
// does not serve to one of its proxied names is refused.
func (s *server) record(host, label string, proxied bool) domains.Record {
	b := s.pub.base
	if b.Domain == "" || proxied && b.PublicIP.IsValid() {
		ip := b.PublicIP
		if !ip.IsValid() {
			ip = netip.IPv4Unspecified()
		}
		r := domains.RecordFor(host, label, "", ip)
		if r.Type == "CNAME" {
			r = domains.Record{Type: "A", Name: host, Value: ip.Unmap().String()}
			if ip.Is6() && !ip.Is4In6() {
				r.Type = "AAAA"
			}
		}
		return r
	}
	return domains.RecordFor(host, label, b.Domain, b.PublicIP)
}

func (s *server) addDomain(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("p")
	var b struct {
		Host    string `json:"host"`
		Service string `json:"service"`
	}
	if !decode(w, r, &b) {
		return
	}
	host, err := domains.Normalize(b.Host, s.pub.base.Domain, s.pub.base.PublicIPs())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if rec := domains.RecordFor(host, "x", s.pub.base.Domain, s.pub.base.PublicIP); s.pub.base.Domain != "" && rec.Type != "CNAME" && !s.pub.base.PublicIP.IsValid() {
		writeError(w, http.StatusBadRequest, host+" cannot hold a CNAME, so it needs this server's address, which Zyphron does not know: set ZYPHRON_PUBLIC_IP in /etc/zyphron/server.env and restart zyphron-server")
		return
	}
	if err := s.domains.AddDomain(r.Context(), project, b.Service, host); err != nil {
		if errors.Is(err, db.ErrDomainTaken) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		s.fail(w, "add domain", err)
		return
	}
	label := s.label(r.Context(), project)
	proxied, _ := s.domains.CloudflareOn(r.Context(), project)
	defer func() {
		select {
		case s.domainAdded <- struct{}{}:
		default: // one check is due already
		}
	}()
	made, note := s.makeRecord(r.Context(), project, label, host)
	s.audit(r, "domain.add", map[string]any{"project": project, "service": b.Service, "host": host, "record_made": made})
	why := "waiting for DNS: create the record below; Zyphron checks every minute"
	if made {
		why = "Zyphron made the record in Cloudflare; waiting for DNS to answer with it"
	}
	writeJSON(w, http.StatusCreated, domainView{Made: made, Note: note,
		Domain: domains.Domain{Host: host, Project: project, Service: b.Service, Status: domains.StatusPending,
			Why: why},
		Record: s.record(host, label, proxied)})
}

func (s *server) listDomains(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("p")
	ds, err := s.domains.ListDomains(r.Context(), project)
	if err != nil {
		s.fail(w, "list domains", err)
		return
	}
	out := make([]domainView, 0, len(ds))
	for _, d := range ds {
		out = append(out, domainView{Domain: d, Record: s.record(d.Host, d.Label, d.Proxied)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) removeDomain(w http.ResponseWriter, r *http.Request) {
	project, host := r.PathValue("p"), r.PathValue("host")
	if h, err := domains.Normalize(host, s.pub.base.Domain, s.pub.base.PublicIPs()); err == nil {
		host = h // as it was stored
	}
	s.pub.mu.Lock()
	defer s.pub.mu.Unlock()
	if err := s.domains.RemoveDomain(r.Context(), project, host); err != nil {
		s.fail(w, "remove domain", err)
		return
	}
	if _, err := s.pub.publish(r.Context(), nil); err != nil {
		s.fail(w, "publish", fmt.Errorf("domain removed, plan not published: %w", err))
		return
	}
	s.dropRecord(r.Context(), host)
	s.audit(r, "domain.remove", map[string]any{"project": project, "host": host})
	w.WriteHeader(http.StatusNoContent)
}

// setStatusPage makes /status/<project> public, or takes it away.
func (s *server) setStatusPage(w http.ResponseWriter, r *http.Request) {
	var b struct {
		On *bool `json:"on"`
	}
	if !decode(w, r, &b) {
		return
	}
	if b.On == nil {
		writeError(w, http.StatusBadRequest, "on (true or false) is required")
		return
	}
	if err := s.domains.SetStatusPage(r.Context(), r.PathValue("p"), *b.On); err != nil {
		s.fail(w, "status page", err)
		return
	}
	s.audit(r, "project.status_page", map[string]any{"project": r.PathValue("p"), "on": *b.On})
	writeJSON(w, http.StatusOK, map[string]any{"on": *b.On, "path": "/status/" + r.PathValue("p")})
}
