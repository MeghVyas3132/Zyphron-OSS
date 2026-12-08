package cli

import (
	"net/http"
	"strings"
	"testing"
)

func TestAdoptCommands(t *testing.T) {
	var rc recorder
	srv := rc.server(t, http.StatusCreated, `{"name":"legacy-db-1"}`)
	out, err := run(t, "adopt", "shop", "legacy-db-1", "--memory", "512", "--restart", "unless-stopped", "--server", srv.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	if want := `POST /v1/projects/shop/adopted Bearer t {"name":"legacy-db-1","memory_mb":512,"restart":"unless-stopped"}`; rc.reqs[0] != want ||
		!strings.Contains(out, "never") {
		t.Fatalf("requests %q, output %q", rc.reqs, out)
	}

	var lr recorder
	ls := lr.server(t, http.StatusOK, `{"adopted":[{"name":"legacy-db-1","project":"shop","id":"0123456789abcdef","compose_project":"legacy",
		"compose_service":"db","memory_mb":512,"restart":"unless-stopped","spec":{"image_id":"sha256:pg16"}}]}`)
	out, err = run(t, "adopted", "list", "shop", "--server", ls.URL, "--token", "t")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"legacy-db-1", "0123456789ab", "legacy/db", "512", "unless-stopped", "recorded"} {
		if !strings.Contains(out, s) {
			t.Fatalf("list output lacks %q:\n%s", s, out)
		}
	}

	var fr recorder
	fs := fr.server(t, http.StatusNoContent, ``)
	if _, err := run(t, "adopted", "forget", "shop", "legacy-db-1", "--server", fs.URL, "--token", "t"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(fr.reqs[0], "DELETE /v1/projects/shop/adopted/legacy-db-1 ") {
		t.Fatalf("requests %q", fr.reqs)
	}
}
