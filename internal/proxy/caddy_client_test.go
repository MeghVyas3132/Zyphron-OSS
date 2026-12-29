package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// An app that sends everybody to https has answered: the probe does not follow
// it there, where nobody listens.
func TestProbeTakesARedirectForAnAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://127.0.0.1:1/", http.StatusMovedPermanently)
	}))
	defer srv.Close()
	if code, err := (Prober{Addr: srv.URL}).Probe(t.Context(), "shop-web-r1-1:3000", "/"); err != nil || code != http.StatusMovedPermanently {
		t.Fatal(code, err)
	}
}
