package cloudflare_test

import (
	"errors"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/cloudflare/cftest"
)

func TestEnsureChangesOnlyItsOwnRecords(t *testing.T) {
	api := cftest.New(t, "tok", "example.com")
	cf := cloudflare.Client{Token: "tok", API: api.URL}
	ctx := t.Context()
	here := []cloudflare.Record{{Type: "A", Content: "203.0.113.7"}, {Type: "AAAA", Content: "2001:db8::7"}}

	if made, err := cf.Ensure(ctx, "*.Example.com.", here); err != nil || !made || api.At("*.example.com") != "A 203.0.113.7, AAAA 2001:db8::7" {
		t.Fatalf("made %v, %v: %s", made, err, api.At("*.example.com"))
	}
	if made, err := cf.Ensure(ctx, "*.example.com", here); err != nil || made {
		t.Fatalf("a second time: made %v, %v", made, err)
	}
	// Its own record follows; from addresses to a CNAME, which cannot be side by side.
	if _, err := cf.Ensure(ctx, "*.example.com", []cloudflare.Record{{Type: "CNAME", Content: "a.example.net"}}); err != nil || api.At("*.example.com") != "CNAME a.example.net" {
		t.Fatalf("%v: %s", err, api.At("*.example.com"))
	}
	// Somebody else's stays, and nothing next to it changes.
	api.Put("example.com", cloudflare.Record{Type: "A", Name: "www.example.com", Content: "198.51.100.9"})
	if _, err := cf.Ensure(ctx, "www.example.com", here); !errors.Is(err, cloudflare.ErrTaken) || api.At("www.example.com") != "A 198.51.100.9" {
		t.Fatalf("%v: %s", err, api.At("www.example.com"))
	}
	if err := cf.RemoveOurs(ctx, "www.example.com"); err != nil || api.At("www.example.com") == "" {
		t.Fatalf("removed a record of somebody else (%v)", err)
	}
	if err := cf.RemoveOurs(ctx, "*.example.com"); err != nil || api.At("*.example.com") != "" {
		t.Fatalf("own record stays: %v %s", err, api.At("*.example.com"))
	}
	if _, err := cf.Ensure(ctx, "a.example.org", here); !errors.Is(err, cloudflare.ErrNoRecord) {
		t.Fatalf("a zone the token cannot see: %v", err)
	}
	if err := cf.RemoveOurs(ctx, "a.example.org"); err != nil {
		t.Fatalf("nothing to remove: %v", err)
	}
	// A read-only token is found out without changing anything.
	api.Refuse("Authentication error")
	if err := cf.CanEdit(ctx, "www.example.com"); err == nil {
		t.Fatal("a token that cannot write passes")
	}
}
