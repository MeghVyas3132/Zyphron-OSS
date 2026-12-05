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
}

type domainView struct {
	domains.Domain
	Record domains.Record `json:"record"`
}

// record is the DNS record the owner creates for host. Without a base domain
// (sslip.io quick start) there is no name to CNAME to: an address record.
func (s *server) record(host, project string) domains.Record {
	b := s.pub.base
	if b.Domain == "" {
		ip := b.PublicIP
		if !ip.IsValid() {
			ip = netip.IPv4Unspecified()
		}
		r := domains.RecordFor(host, project, "", ip)
		if r.Type == "CNAME" {
			r = domains.Record{Type: "A", Name: host, Value: ip.Unmap().String()}
			if ip.Is6() && !ip.Is4In6() {
				r.Type = "AAAA"
			}
		}
		return r
	}
	return domains.RecordFor(host, project, b.Domain, b.PublicIP)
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
	host, err := domains.Normalize(b.Host, s.pub.base.Domain)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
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
	s.audit(r, "domain.add", map[string]any{"project": project, "service": b.Service, "host": host})
	writeJSON(w, http.StatusCreated, domainView{
		Domain: domains.Domain{Host: host, Project: project, Service: b.Service, Status: domains.StatusPending,
			Why: "waiting for DNS: create the record below; Zyphron checks every minute"},
		Record: s.record(host, project)})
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
		out = append(out, domainView{Domain: d, Record: s.record(d.Host, project)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) removeDomain(w http.ResponseWriter, r *http.Request) {
	project, host := r.PathValue("p"), r.PathValue("host")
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
	s.audit(r, "domain.remove", map[string]any{"project": project, "host": host})
	w.WriteHeader(http.StatusNoContent)
}
