package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
)

type existingRow struct {
	plan.ExistingApp
	Projects []string `json:"projects"`
	URL      string
	Running  int
}

// existing lists what runs here without Zyphron.
func (h *handler) existing(w http.ResponseWriter, r *http.Request) {
	var d struct {
		Apps   []existingRow
		Silent string
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	code, body := h.call(r.WithContext(ctx), http.MethodGet, "/v1/existing", nil)
	if code != http.StatusOK {
		d.Silent = apiError(body)
	} else if err := json.Unmarshal(body, &d.Apps); err != nil {
		h.oops(w, "read the containers", err)
		return
	}
	for i := range d.Apps {
		a := &d.Apps[i]
		a.URL = "/app/existing/" + url.PathEscape(a.App)
		for _, c := range a.Containers {
			if c.State == "running" {
				a.Running++
			}
		}
	}
	h.show(w, "existing", "Apps already here", "overview", d)
}

type existingData struct {
	App, Name string
	api.Import
	Adopted []string // the owner's choices, carried along
	Moved   []string
}

// Choose is the page with container c adopted, or moved, instead.
func (d existingData) Choose(c, how string) string {
	not := func(x string) bool { return x == c }
	q := url.Values{"adopt": slices.DeleteFunc(slices.Clone(d.Adopted), not), "service": slices.DeleteFunc(slices.Clone(d.Moved), not)}
	q.Add(how, c)
	return "?" + q.Encode()
}

// existingApp shows what bringing an app in would do.
func (h *handler) existingApp(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := existingData{App: r.PathValue("app"), Adopted: q["adopt"], Moved: q["service"]}
	d.Name = strings.TrimPrefix(d.App, "container:")
	code, body := h.call(r, http.MethodGet, "/v1/existing/"+url.PathEscape(d.App)+"?"+url.Values{"adopt": d.Adopted, "service": d.Moved}.Encode(), nil)
	if code != http.StatusOK {
		h.notFound(w, r, "This app could not be read: "+apiError(body)+".")
		return
	}
	if err := json.Unmarshal(body, &d.Import); err != nil {
		h.oops(w, "read the app", err)
		return
	}
	h.show(w, "existing-app", d.Name, "overview", d)
}
