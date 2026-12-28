package web

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
)

type drillData struct {
	plan.DrillStatus
	Base  string // of the service's page
	Quiet string // why nothing can be said
}

// drill is the part of a service's page that shows the drill of it that runs, or
// the last one.
func (h *handler) drill(w http.ResponseWriter, r *http.Request) {
	d := drillData{Base: "/app" + servicePath(r)[len("/v1"):]}
	if code, b := h.call(r, http.MethodGet, "/v1/drill", nil); code != http.StatusOK {
		d.Quiet = apiError(b)
	} else if err := json.Unmarshal(b, &d.DrillStatus); err != nil {
		d.Quiet = "the answer could not be read"
	}
	if d.Drill != nil && !d.Running && (d.Drill.Project != r.PathValue("p") || d.Drill.Service != r.PathValue("s")) {
		d.Drill = nil // another service's, and over: not this page's news
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.pages["service"].ExecuteTemplate(w, "drill", d); err != nil {
		h.Log.Error("render", "page", "drill", "err", err)
	}
}

func (h *handler) startDrill(w http.ResponseWriter, r *http.Request) {
	rate, _ := strconv.Atoi(field(r, "max_rate"))
	h.act(w, r, http.MethodPost, servicePath(r)+"/drill", plan.Drill{Kind: field(r, "kind"), Path: field(r, "path"), MaxRate: rate,
		Anyway: field(r, "anyway") != ""}, "Started", "")
}
