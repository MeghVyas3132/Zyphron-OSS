package web

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
)

func TestExistingAppPage(t *testing.T) {
	d := existingData{App: "shop", Name: "shop", Moved: []string{"db"}, Adopted: []string{"web", "x&y"}, Import: api.Import{Project: "shop",
		Services: []api.ImportService{{Name: "web", Container: "web", Env: []string{"KEY"}}}, Adopt: []api.ImportAdopt{{Container: "db", Why: "postgres"}}}}
	q, err := url.ParseQuery(strings.TrimPrefix(d.Choose("db", "adopt"), "?"))
	if err != nil || strings.Join(q["adopt"], " ") != "web x&y db" || len(q["service"]) != 0 {
		t.Fatalf("a new choice replaces the one before: %v %v", q, err)
	}
	w := httptest.NewRecorder()
	parsed(t).show(w, "existing-app", "shop", "overview", d)
	for _, want := range []string{"Bring it in", "KEY", `name="service" value="db"`, `value="x&amp;y"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("no %q", want)
		}
	}
}
