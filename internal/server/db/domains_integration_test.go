//go:build integration

package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/release"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/domains"
)

func TestDomains(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	for _, p := range []string{"shop", "blog"} {
		if err := d.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []compile.Service{{Name: "worker"}, {Name: "web", Port: 8080}, {Name: "api", Port: 3000}} {
		if err := d.PutService(ctx, "shop", s); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.PutService(ctx, "blog", compile.Service{Name: "web", Port: 80}); err != nil {
		t.Fatal(err)
	}
	// No service named: the project's first routed service (web, not worker).
	if err := d.AddDomain(ctx, "shop", "", "shop.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := d.AddDomain(ctx, "shop", "api", "api.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := d.AddDomain(ctx, "shop", "worker", "w.example.com"); err == nil {
		t.Fatal("a domain for a service without a port accepted")
	}
	if err := d.AddDomain(ctx, "shop", "nope", "x.example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing service: %v", err)
	}
	// Review Focus 2: one host, one project.
	if err := d.AddDomain(ctx, "blog", "", "shop.example.com"); !errors.Is(err, ErrDomainTaken) {
		t.Fatalf("host of another project: %v", err)
	}
	if err := d.AddDomain(ctx, "shop", "", "shop.example.com"); !errors.Is(err, ErrExists) {
		t.Fatalf("same host again: %v", err)
	}
	list, err := d.ListDomains(ctx, "shop")
	if err != nil || len(list) != 2 || list[0].Host != "api.example.com" || list[0].Service != "api" ||
		list[1].Service != "web" || list[1].Status != domains.StatusPending {
		t.Fatalf("list %+v, %v", list, err)
	}
	// Pending domains are not routed; verified and failing ones are.
	hosts := func() []string {
		snap, err := d.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range snap.Projects {
			for _, s := range p.Services {
				out = append(out, s.Domains...)
			}
		}
		return out
	}
	if h := hosts(); len(h) != 0 {
		t.Fatalf("pending domains routed: %v", h)
	}
	at := time.Now().UTC().Truncate(time.Second)
	if err := d.SetDomainStatus(ctx, "shop.example.com", domains.StatusVerified, "ok", at); err != nil {
		t.Fatal(err)
	}
	if err := d.SetDomainStatus(ctx, "api.example.com", domains.StatusFailing, "moved", at); err != nil {
		t.Fatal(err)
	}
	if h := hosts(); len(h) != 2 {
		t.Fatalf("routed %v, want both", h)
	}
	all, err := d.Domains(ctx)
	if err != nil || len(all) != 2 {
		t.Fatalf("all %+v, %v", all, err)
	}
	for _, x := range all {
		if !x.CheckedAt.Equal(at) || (x.Host == "api.example.com" && (!x.FailingSince.Equal(at) || x.Why != "moved")) ||
			(x.Host == "shop.example.com" && !x.FailingSince.IsZero()) {
			t.Fatalf("domain %+v", x)
		}
	}
	// failing_since keeps its first time while the domain keeps failing.
	if err := d.SetDomainStatus(ctx, "api.example.com", domains.StatusFailing, "moved", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	all, _ = d.Domains(ctx)
	for _, x := range all {
		if x.Host == "api.example.com" && !x.FailingSince.Equal(at) {
			t.Fatalf("failing since moved: %+v", x)
		}
	}
	// Setting a service again keeps its domains.
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: 8081}); err != nil {
		t.Fatal(err)
	}
	if h := hosts(); len(h) != 2 {
		t.Fatalf("after services set: %v", h)
	}
	if err := d.RemoveDomain(ctx, "blog", "shop.example.com"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed another project's domain: %v", err)
	}
	if err := d.RemoveDomain(ctx, "shop", "shop.example.com"); err != nil {
		t.Fatal(err)
	}
	if list, _ := d.ListDomains(ctx, "shop"); len(list) != 1 {
		t.Fatalf("after remove: %+v", list)
	}
}

// The Cloudflare switch is per project: the plan marks its routes and the DNS
// checks accept Cloudflare's addresses for its domains.
func TestCloudflareSwitch(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web", Port: 8080}); err != nil {
		t.Fatal(err)
	}
	if err := d.AddDomain(ctx, "shop", "", "shop.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetCloudflare(ctx, "shop", true); err != nil {
		t.Fatal(err)
	}
	snap, err := d.Snapshot(ctx)
	if err != nil || len(snap.Projects) != 1 || !snap.Projects[0].Cloudflare {
		t.Fatalf("snapshot %+v, %v", snap.Projects, err)
	}
	ds, err := d.Domains(ctx)
	if err != nil || len(ds) != 1 || !ds[0].Proxied {
		t.Fatalf("domains %+v, %v", ds, err)
	}
	if on, err := d.CloudflareOn(ctx, "shop"); err != nil || !on {
		t.Fatalf("CloudflareOn %v, %v", on, err)
	}
	if err := d.SetCloudflare(ctx, "nope", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
}

// The project's address, and a domain added without a service, go to the
// service that is live, not to an older one that was never deployed; and they
// stay there when that one is.
func TestMainService(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if err := d.CreateProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	for _, s := range []compile.Service{{Name: "api", Port: 3000}, {Name: "web", Port: 8080}} {
		if err := d.PutService(ctx, "shop", s); err != nil {
			t.Fatal(err)
		}
	}
	deploy := func(name, kind string) {
		t.Helper()
		id, err := d.CreateRelease(ctx, "shop", name, name+":1", "")
		if err != nil {
			t.Fatal(err)
		}
		if kind == "" {
			return
		}
		if _, err := d.RecordEvents(ctx, []release.Event{{ID: id + "-1", Service: "shop-" + name, Release: id, Kind: kind, At: time.Now()}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want, host string) {
		t.Helper()
		snap, err := d.Snapshot(ctx)
		if err != nil || snap.Projects[0].Main != want {
			t.Fatalf("main service %q, want %q (%v)", snap.Projects[0].Main, want, err)
		}
		if err := d.AddDomain(ctx, "shop", "", host); err != nil {
			t.Fatal(err)
		}
		list, err := d.ListDomains(ctx, "shop")
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range list {
			if x.Host == host && x.Service != want {
				t.Fatalf("%s went to %s, want %s", host, x.Service, want)
			}
		}
	}
	deploy("api", release.KindFailed)
	deploy("web", release.KindPromoted)
	check("web", "a.example.com")
	deploy("api", "")
	check("web", "b.example.com")
	deploy("api", release.KindPromoted)
	check("web", "c.example.com")
	if err := d.PutService(ctx, "shop", compile.Service{Name: "web"}); err != nil { // a worker now
		t.Fatal(err)
	}
	deploy("api", release.KindPromoted)
	check("api", "d.example.com")
}
