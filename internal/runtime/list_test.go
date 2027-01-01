package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A Docker that could not write a container's state (a full disk) goes on
// listing it as running after it ended. Inspect knows better.
func TestListDoesNotBelieveAStaleRunning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.47")
		body := "{}"
		switch p := r.URL.Path; {
		case strings.HasSuffix(p, "/containers/json"):
			body = `[{"Id":"dead","Names":["/dead"],"State":"running","Status":"Up 2 hours (healthy)"},
				{"Id":"up","Names":["/up"],"State":"running","Status":"Up 2 hours"},
				{"Id":"odd","Names":["/odd"],"State":"running","Status":"Up 2 hours"},
				{"Id":"gone","Names":["/gone"],"State":"running","Status":"Up 2 hours"},
				{"Id":"off","Names":["/off"],"State":"exited","Status":"Exited (0)"}]`
		case strings.HasSuffix(p, "/containers/dead/json"):
			body = `{"Id":"dead","State":{"Status":"exited","Running":false,"ExitCode":128}}`
		case strings.HasSuffix(p, "/containers/up/json"):
			body = `{"Id":"up","State":{"Status":"running","Running":true}}`
		case strings.HasSuffix(p, "/containers/odd/json"):
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasSuffix(p, "/containers/gone/json"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(p, "/containers/off/json"):
			t.Error("asked about a container that is not said to run")
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", strings.Replace(srv.URL, "http", "tcp", 1))
	d, err := NewDocker()
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	running := map[string]bool{}
	for _, o := range got {
		running[o.Name] = o.Running
		if o.Name == "dead" && (o.State != "exited" || strings.HasPrefix(o.Status, "Up")) {
			t.Errorf("dead: %+v", o)
		}
	}
	// No answer about one is no news: the list's word stands. One that went away meanwhile is not there.
	if len(running) != 4 || running["dead"] || !running["up"] || !running["odd"] || running["off"] {
		t.Fatalf("running = %v", running)
	}
}
