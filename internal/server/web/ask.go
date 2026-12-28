package web

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

type askData struct {
	Model, Provider string
	Incident        int64
	Suggestions     []string
}

// asks says whether questions can be asked.
func (h *handler) asks(r *http.Request) bool {
	if h.Explain == nil {
		return false
	}
	c, err := h.Explain.Get(r.Context())
	return err == nil && c != nil
}

func (h *handler) askPage(w http.ResponseWriter, r *http.Request) {
	if !h.asks(r) {
		http.Redirect(w, r, "/app/settings#explain", http.StatusSeeOther)
		return
	}
	c, _ := h.Explain.Get(r.Context())
	d := askData{Model: c.Model, Provider: c.Name(), Suggestions: []string{"How is the server doing?", "What went wrong this week?", "Is anything running out?"}}
	d.Incident, _ = strconv.ParseInt(r.URL.Query().Get("incident"), 10, 64)
	h.show(w, "ask", "Ask", "ask", d)
}

func (h *handler) ask(w http.ResponseWriter, r *http.Request) {
	question := field(r, "question")
	incident, _ := strconv.ParseInt(field(r, "incident"), 10, 64)
	code, b := h.call(r, http.MethodPost, "/v1/explain", map[string]any{"question": question, "incident": incident, "earlier": field(r, "earlier")})
	var out struct{ Answer, Model string }
	if code != http.StatusOK || json.Unmarshal(b, &out) != nil {
		h.refuse(w, code, apiError(b))
		return
	}
	if question == "" {
		question = "What happened in this incident?"
	}
	d := struct {
		Question, Model, Earlier string
		Lines                    []string
	}{Question: question, Model: out.Model, Earlier: "Question: " + question + "\nAnswer: " + out.Answer}
	for _, l := range strings.Split(out.Answer, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			d.Lines = append(d.Lines, l)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.pages["ask"].ExecuteTemplate(w, "answer", d); err != nil {
		h.Log.Error("render", "page", "answer", "err", err)
	}
}
