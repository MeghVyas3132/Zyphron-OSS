package web

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSetupGuide(t *testing.T) {
	if guideOf([]setupStep{{Name: "a", Done: true}}) != nil {
		t.Fatal("shown although all is done")
	}
	w := httptest.NewRecorder()
	parsed(t).show(w, "overview", "Overview", "overview", overviewData{Setup: guideOf([]setupStep{{Name: "Backups", Why: "because", URL: "/app/backups"}, {Name: "GitHub", Done: true}})})
	for _, want := range []string{"1 of 2 done", `<a href="/app/backups">Backups</a>`, "Put this away"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("no %q", want)
		}
	}
}
