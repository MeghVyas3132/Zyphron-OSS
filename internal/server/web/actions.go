package web

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/plan"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/api"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

func (h *handler) mountActions(app *http.ServeMux) {
	app.HandleFunc("POST /app/logout", h.logout)
	app.HandleFunc("POST /app/projects", h.createProject)
	app.HandleFunc("POST /app/apps", h.createApp)
	app.HandleFunc("GET /app/repos", func(w http.ResponseWriter, r *http.Request) { h.pass(w, r, "/v1/github/repos") })
	app.HandleFunc("GET /app/address", func(w http.ResponseWriter, r *http.Request) {
		q := url.Values{}
		for _, k := range []string{"name", "for", "project"} {
			q.Set(k, r.URL.Query().Get(k))
		}
		h.pass(w, r, "/v1/addresses?"+q.Encode())
	})
	app.HandleFunc("POST /app/projects/{p}/address", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPut, projectPath(r)+"/address", map[string]any{"subdomain": strings.ToLower(field(r, "subdomain")),
			"take": r.FormValue("take") == "on"}, "Address changed", "")
	})
	app.HandleFunc("POST /app/settings/cloudflare", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPut, "/v1/cloudflare", map[string]string{"token": field(r, "token")}, "Cloudflare connected", "")
	})
	app.HandleFunc("POST /app/settings/cloudflare/disconnect", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, "/v1/cloudflare", nil, "Cloudflare disconnected", "")
	})
	app.HandleFunc("POST /app/projects/{p}/services", h.createService)
	app.HandleFunc("POST /app/projects/{p}/domains", h.addDomain)
	app.HandleFunc("POST /app/projects/{p}/domains/{host}/remove", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, projectPath(r)+"/domains/"+url.PathEscape(r.PathValue("host")), nil, "Domain removed", "")
	})
	app.HandleFunc("POST /app/projects/{p}/cloudflare", func(w http.ResponseWriter, r *http.Request) {
		on := r.FormValue("proxied") == "on"
		h.act(w, r, http.MethodPut, projectPath(r)+"/cloudflare", map[string]bool{"proxied": on}, "Cloudflare switch saved", "")
	})
	app.HandleFunc("POST /app/projects/{p}/status-page", func(w http.ResponseWriter, r *http.Request) {
		on := r.FormValue("on") == "on"
		h.act(w, r, http.MethodPut, projectPath(r)+"/status-page", map[string]bool{"on": on}, map[bool]string{true: "Status page is public", false: "Status page is gone"}[on], "")
	})
	app.HandleFunc("POST /app/projects/{p}/adopted/{name}/forget", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, projectPath(r)+"/adopted/"+url.PathEscape(r.PathValue("name")), nil, "Container released; it keeps running", "")
	})
	app.HandleFunc("POST /app/projects/{p}/delete", func(w http.ResponseWriter, r *http.Request) {
		h.remove(w, r, r.PathValue("p"), projectPath(r), "/app/")
	})
	app.HandleFunc("POST /app/projects/{p}/services/{s}/delete", func(w http.ResponseWriter, r *http.Request) {
		h.remove(w, r, r.PathValue("s"), servicePath(r), "/app/projects/"+url.PathEscape(r.PathValue("p")))
	})
	app.HandleFunc("POST /app/projects/{p}/services/{s}/container", h.saveContainer)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/http", h.saveHTTP)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/deploy", h.deploy)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/forget", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPost, servicePath(r)+"/forget", nil, "Forgotten: it learns anew", "")
	})
	app.HandleFunc("GET /app/projects/{p}/services/{s}/drill", h.drill)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/drill", h.startDrill)
	app.HandleFunc("POST /app/drill/stop", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, "/v1/drill", nil, "Stopping", "")
	})
	app.HandleFunc("POST /app/existing/{app}", func(w http.ResponseWriter, r *http.Request) {
		into := field(r, "into")
		h.act(w, r, http.MethodPost, "/v1/existing/"+url.PathEscape(r.PathValue("app")),
			map[string]any{"into": into, "adopt": r.Form["adopt"], "service": r.Form["service"]}, "", "/app/projects/"+url.PathEscape(into))
	})
	app.HandleFunc("POST /app/containers/{name}/{what}", func(w http.ResponseWriter, r *http.Request) {
		what, said := "stop", "Container stopped"
		if r.PathValue("what") == "start" {
			what, said = "start", "Container started"
		}
		h.act(w, r, http.MethodPost, "/v1/containers/"+url.PathEscape(r.PathValue("name"))+"/"+what, nil, said, "")
	})
	app.HandleFunc("POST /app/backups", func(w http.ResponseWriter, r *http.Request) {
		q := plan.BackupAsk{Start: r.FormValue("start"), Database: r.FormValue("database"), Snapshot: r.FormValue("snapshot")}
		said := map[string]string{plan.BackupTest: "Testing a restore", plan.BackupRestore: "Restoring a copy",
			plan.BackupSetup: "Setting up the backups", plan.BackupAdd: q.Database + " is in the next backup", plan.BackupDrop: q.Database + " is backed up no more"}[q.Start]
		if q.Start == plan.BackupSetup {
			q.Setup = &plan.BackupSetupAsk{Where: field(r, "where"), KeyID: field(r, "key_id"), Secret: field(r, "secret"), Password: field(r, "password")}
		}
		h.act(w, r, http.MethodPost, "/v1/backups", q, cmp.Or(said, "Backing up"), "")
	})
	app.HandleFunc("POST /app/projects/{p}/services/{s}/rollback", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPost, servicePath(r)+"/rollback", map[string]string{"release": r.FormValue("release")}, "Rolling back", "")
	})
	for action, said := range map[string]string{plan.ActionPromote: "Promoting", plan.ActionPause: "Release paused",
		plan.ActionResume: "Release resumed", plan.ActionAbort: "Going back to the live version"} {
		app.HandleFunc("POST /app/projects/{p}/services/{s}/"+action, func(w http.ResponseWriter, r *http.Request) {
			h.act(w, r, http.MethodPost, servicePath(r)+"/"+action, nil, said, "")
		})
	}
	app.HandleFunc("POST /app/projects/{p}/services/{s}/settings", h.saveService)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/env", h.setEnv)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/env/remove", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPut, servicePath(r), map[string]any{"env_remove": []string{r.FormValue("name")}},
			"Variable removed; the next deploy runs without it", "")
	})
	app.HandleFunc("POST /app/projects/{p}/services/{s}/cron", h.addCron)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/cron/remove", h.removeCron)
	app.HandleFunc("POST /app/projects/{p}/services/{s}/repo", func(w http.ResponseWriter, r *http.Request) {
		repo := field(r, "repo")
		said := "Linked to " + repo
		if repo == "" {
			said = "Repository unlinked"
		}
		h.act(w, r, http.MethodPut, servicePath(r)+"/repo", map[string]string{"repo": repo, "branch": field(r, "branch")}, said, "")
	})
	app.HandleFunc("POST /app/projects/{p}/services/{s}/runs", h.startRun)
	app.HandleFunc("POST /app/runs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPost, "/v1/runs/"+url.PathEscape(r.PathValue("id"))+"/cancel", nil, "Build cancelled", "")
	})
	app.HandleFunc("POST /app/settings/passkeys/begin", func(w http.ResponseWriter, r *http.Request) { h.beginPasskey(w, r, "session") })
	app.HandleFunc("POST /app/settings/passkeys/finish", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := h.finishPasskey(w, r, "session", ""); ok {
			writeJSON(w, http.StatusOK, map[string]string{"next": "/app/settings"})
		}
	})
	app.HandleFunc("POST /app/settings/passkeys/{id}/remove", h.removePasskey)
	app.HandleFunc("POST /app/settings/sessions/close", func(w http.ResponseWriter, r *http.Request) {
		n, err := h.DB.CloseOtherSessions(r.Context(), h.cookie(r, sessionCookie))
		if err != nil {
			h.refuse(w, http.StatusInternalServerError, err.Error())
			return
		}
		h.audit(r, "sessions.close", map[string]int64{"closed": n})
		h.done(w, "Logged out "+plural(int(n), "other session"), "")
	})
	app.HandleFunc("POST /app/settings/github", h.connectGitHub)
	app.HandleFunc("POST /app/settings/email", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPut, "/v1/email", map[string]string{"from": field(r, "from"), "to": field(r, "to"), "server": field(r, "server"),
			"user": field(r, "user"), "password": r.PostFormValue("password"), "resend_key": field(r, "resend_key")}, "A test email is on its way", "")
	})
	app.HandleFunc("POST /app/settings/email/test", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPost, "/v1/email/test", nil, "A test email is on its way", "")
	})
	app.HandleFunc("POST /app/settings/email/remove", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, "/v1/email", nil, "Nobody is emailed any more", "")
	})
	app.HandleFunc("POST /app/ask", h.ask)
	app.HandleFunc("POST /app/server/monitoring", func(w http.ResponseWriter, r *http.Request) {
		on, days := field(r, "on") == "true", 0
		_, _ = fmt.Sscan(field(r, "keep_days"), &days)
		said := "Monitoring is off. What it kept is still on the disk"
		if on {
			said = "Monitoring is starting. The programs are downloaded first, which takes a few minutes"
		}
		h.act(w, r, http.MethodPut, "/v1/monitoring", map[string]any{"on": on, "keep_days": days}, said, "")
	})
	app.HandleFunc("POST /app/server/monitoring/password", h.grafanaPassword)
	app.HandleFunc("POST /app/settings/explain", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPut, "/v1/explain", map[string]string{"provider": field(r, "provider"), "model": field(r, "model"), "key": field(r, "key")}, "Connected. Ask is in the bar above", "/app/ask")
	})
	app.HandleFunc("POST /app/settings/explain/remove", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, "/v1/explain", nil, "Disconnected", "")
	})
	app.HandleFunc("POST /app/settings/tokens", h.createToken)
	app.HandleFunc("POST /app/settings/tokens/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, "/v1/tokens/"+url.PathEscape(r.PathValue("id")), nil, "Token revoked", "")
	})
	app.HandleFunc("POST /app/setup/hide", func(w http.ResponseWriter, _ *http.Request) {
		h.setCookie(w, setupCookie, "hidden", 400*24*time.Hour)
		h.done(w, "Put away. Settings has all of it", "")
	})
	app.HandleFunc("POST /app/server/reboot", h.planReboot)
	app.HandleFunc("POST /app/server/reboot/cancel", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, "/v1/server/reboot", nil, "Restart cancelled", "")
	})
	app.HandleFunc("POST /app/server/update", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPost, "/v1/update", nil, "The update begins within a minute. Your sites are not touched", "")
	})
	app.HandleFunc("POST /app/server/update/check", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodGet, "/v1/update?check=true", nil, "Looked for a newer version", "")
	})
	app.HandleFunc("POST /app/server/update/cancel", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodDelete, "/v1/update", nil, "Not installed", "")
	})
	app.HandleFunc("POST /app/server/update/policy", func(w http.ResponseWriter, r *http.Request) {
		h.act(w, r, http.MethodPut, "/v1/update", plan.UpdatePolicy{Channel: field(r, "channel"), Mode: field(r, "mode"), At: field(r, "at"), Zone: field(r, "zone")}, "Saved", "")
	})
	app.HandleFunc("POST /app/server/clean", func(w http.ResponseWriter, r *http.Request) {
		path := "/v1/server/disk/clean"
		if field(r, "all") == "true" {
			path += "?all=true"
		}
		h.act(w, r, http.MethodPost, path, nil, "Removing unused images", "")
	})
}

// ---- calling the API ----

func (h *handler) call(r *http.Request, method, path string, body any) (int, []byte) {
	return api.Call(r.Context(), h.API, method, path, body)
}

func apiError(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	if s := strings.TrimSpace(string(body)); s != "" {
		return s
	}
	return "the server refused it without saying why"
}

// act makes one API call for a form and tells the page how it went.
func (h *handler) act(w http.ResponseWriter, r *http.Request, method, path string, body any, said, goTo string) {
	code, b := h.call(r, method, path, body)
	if code/100 != 2 {
		h.refuse(w, code, apiError(b))
		return
	}
	h.done(w, said, goTo)
}

// createToken hands the page a token, once: the server keeps only its hash.
func (h *handler) createToken(w http.ResponseWriter, r *http.Request) {
	code, b := h.call(r, http.MethodPost, "/v1/tokens", map[string]string{"name": field(r, "name")})
	var out struct{ Name, Token string }
	if code/100 != 2 || json.Unmarshal(b, &out) != nil {
		h.refuse(w, code, apiError(b))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := h.pages["settings"].ExecuteTemplate(w, "token-made", out); err != nil {
		h.Log.Error("render", "page", "token-made", "err", err)
	}
}

// done closes the form's dialog, says what happened and refreshes the page or
// goes to another.
func (h *handler) done(w http.ResponseWriter, said, goTo string) {
	trigger(w, "zy:done", map[string]string{"message": said, "go": goTo})
	w.WriteHeader(http.StatusNoContent)
}

// refuse shows msg in the form.
func (h *handler) refuse(w http.ResponseWriter, code int, msg string) {
	if msg != "" {
		msg = strings.ToUpper(msg[:1]) + msg[1:]
	}
	trigger(w, "zy:refused", map[string]string{"message": msg})
	w.WriteHeader(code)
}

// trigger sends an htmx event. Headers carry ASCII, so the rest is escaped.
func trigger(w http.ResponseWriter, name string, detail any) {
	b, _ := json.Marshal(map[string]any{name: detail})
	var out strings.Builder
	for _, r := range string(b) {
		switch {
		case r < 0x80:
			out.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&out, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	w.Header().Set("HX-Trigger", out.String())
}

func projectPath(r *http.Request) string { return "/v1/projects/" + url.PathEscape(r.PathValue("p")) }
func servicePath(r *http.Request) string {
	return projectPath(r) + "/services/" + url.PathEscape(r.PathValue("s"))
}

func field(r *http.Request, name string) string { return strings.TrimSpace(r.FormValue(name)) }

// number reads an optional number field into body: empty means zero, which
// the API reads as "the default".
func number(r *http.Request, body map[string]any, name, label string) error {
	v := field(r, name)
	if v == "" {
		body[name] = 0
		return nil
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || (name != "cpus" && name != "slo" && n != float64(int(n))) {
		return fmt.Errorf("%s: %q is not a number Zyphron can use", label, v)
	}
	body[name] = n
	return nil
}

// ---- forms ----

func (h *handler) createProject(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(field(r, "name"))
	h.act(w, r, http.MethodPost, "/v1/projects", map[string]any{"name": name, "subdomain": strings.ToLower(field(r, "subdomain")), "take": r.FormValue("take") == "on"}, "Project created", "/app/projects/"+url.PathEscape(name))
}

// createApp puts a repository online and goes to its first run.
func (h *handler) createApp(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{"repo": field(r, "repo"), "branch": field(r, "branch"), "subdomain": strings.ToLower(field(r, "subdomain")),
		"take": r.FormValue("take") == "on"}
	if err := number(r, body, "port", "Port"); err != nil {
		h.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	code, b := h.call(r, http.MethodPost, "/v1/apps", body)
	var out struct {
		Run string `json:"run"`
	}
	if code/100 != 2 || json.Unmarshal(b, &out) != nil {
		h.refuse(w, code, apiError(b))
		return
	}
	h.done(w, "Building it now", "/app/runs/"+url.PathEscape(out.Run))
}

// pass hands a page's script the API's answer to a read.
func (h *handler) pass(w http.ResponseWriter, r *http.Request, path string) {
	code, b := h.call(r, http.MethodGet, path, nil)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(b) //nolint:gosec // JSON, and served as such
}

func (h *handler) createService(w http.ResponseWriter, r *http.Request) {
	name := strings.ToLower(field(r, "name"))
	if name == "" {
		h.refuse(w, http.StatusBadRequest, "Give the service a name")
		return
	}
	project := r.PathValue("p")
	snap, err := h.DB.Snapshot(r.Context())
	if err != nil {
		h.refuse(w, http.StatusInternalServerError, err.Error())
		return
	}
	// The API's PUT also changes a service that exists; this form only adds.
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			if p.Name == project && s.Name == name {
				h.refuse(w, http.StatusConflict, project+" already has a service called "+name)
				return
			}
		}
	}
	body := map[string]any{"health_path": field(r, "health_path")}
	for _, f := range [][2]string{{"port", "Port"}, {"memory_mb", "Memory"}} {
		if err := number(r, body, f[0], f[1]); err != nil {
			h.refuse(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	h.act(w, r, http.MethodPut, projectPath(r)+"/services/"+url.PathEscape(name), body, "Service created",
		"/app/projects/"+url.PathEscape(project)+"/"+url.PathEscape(name))
}

func (h *handler) saveService(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{"health_path": field(r, "health_path"), "strategy": field(r, "strategy"), "require_tests": r.FormValue("require_tests") == "on",
		"no_heal": r.FormValue("heal") != "on"}
	for _, f := range [][2]string{{"port", "Port"}, {"replicas", "Copies"}, {"max_replicas", "Copies under load"}, {"memory_mb", "Memory"}, {"max_memory_mb", "Highest memory"}, {"cpus", "CPUs"}, {"slo", "Requests to answer"}} {
		if err := number(r, body, f[0], f[1]); err != nil {
			h.refuse(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	h.act(w, r, http.MethodPut, servicePath(r), body, "Settings saved", "")
}

// remove deletes a service or project whose name was typed to confirm it.
func (h *handler) remove(w http.ResponseWriter, r *http.Request, name, path, goTo string) {
	if field(r, "confirm") != name {
		h.refuse(w, http.StatusBadRequest, "That is not its name: type "+name)
		return
	}
	h.act(w, r, http.MethodDelete, path, nil, name+" deleted", goTo)
}

// lines reads a field with one entry per line.
func lines(r *http.Request, name string) []string {
	out := []string{}
	for _, l := range strings.Split(r.FormValue(name), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (h *handler) saveContainer(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{"networks": lines(r, "networks")}
	var err error
	if body["command"], err = plan.SplitCommand(written(r, "command")); err == nil {
		if body["release_command"], err = plan.SplitCommand(written(r, "release_command")); err == nil {
			body["volumes"], err = plan.ParseMounts(lines(r, "volumes"))
		}
	}
	if err != nil {
		h.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	h.act(w, r, http.MethodPut, servicePath(r), body, "Saved; the next deploy uses it", "")
}

func (h *handler) saveHTTP(w http.ResponseWriter, r *http.Request) {
	rules, err := plan.ParseHTTPRules(lines(r, "request_headers"), lines(r, "response_headers"), lines(r, "redirects"),
		lines(r, "paths"), r.FormValue("compress") == "on")
	if err != nil {
		h.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	h.act(w, r, http.MethodPut, servicePath(r), map[string]any{"http": rules}, "Rules saved; they apply now", "")
}

func (h *handler) deploy(w http.ResponseWriter, r *http.Request) {
	h.act(w, r, http.MethodPost, servicePath(r)+"/deploy", map[string]any{"image": field(r, "image"),
		"strategy": field(r, "strategy"), "replace": r.FormValue("replace") == "on", "override": field(r, "override")}, "Release started", "")
}

func (h *handler) setEnv(w http.ResponseWriter, r *http.Request) {
	name := field(r, "name")
	if name == "" || strings.ContainsAny(name, "= \t\n") {
		h.refuse(w, http.StatusBadRequest, "A variable's name has no spaces and no =")
		return
	}
	h.act(w, r, http.MethodPut, servicePath(r), map[string]any{"env": map[string]string{name: r.FormValue("value")}},
		name+" saved; the next deploy uses it", "")
}

// cron returns the service's cron jobs, to send back changed: the API
// replaces the whole list.
func (h *handler) cron(r *http.Request) ([]plan.CronJob, error) {
	snap, err := h.DB.Snapshot(r.Context())
	if err != nil {
		return nil, err
	}
	for _, p := range snap.Projects {
		for _, s := range p.Services {
			if p.Name == r.PathValue("p") && s.Name == r.PathValue("s") {
				return s.Cron, nil
			}
		}
	}
	return nil, errors.New("this service does not exist any more")
}

func (h *handler) addCron(w http.ResponseWriter, r *http.Request) {
	jobs, err := h.cron(r)
	if err != nil {
		h.refuse(w, http.StatusConflict, err.Error())
		return
	}
	command, err := plan.SplitCommand(r.FormValue("command"))
	if err != nil {
		h.refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	jobs = append(slices.Clone(jobs), plan.CronJob{Name: field(r, "name"), Schedule: field(r, "schedule"),
		Command: command, Timezone: field(r, "timezone")})
	h.act(w, r, http.MethodPut, servicePath(r), map[string]any{"cron": jobs}, "Cron job added", "")
}

func (h *handler) removeCron(w http.ResponseWriter, r *http.Request) {
	jobs, err := h.cron(r)
	if err != nil {
		h.refuse(w, http.StatusConflict, err.Error())
		return
	}
	jobs = slices.DeleteFunc(slices.Clone(jobs), func(j plan.CronJob) bool { return j.Name == r.FormValue("name") })
	if jobs == nil {
		jobs = []plan.CronJob{}
	}
	h.act(w, r, http.MethodPut, servicePath(r), map[string]any{"cron": jobs}, "Cron job removed", "")
}

// written is a text of several lines as it was written: a browser sends each
// line's end as two characters.
func written(r *http.Request, name string) string {
	return strings.ReplaceAll(r.FormValue(name), "\r\n", "\n")
}

func (h *handler) addDomain(w http.ResponseWriter, r *http.Request) {
	code, b := h.call(r, http.MethodPost, projectPath(r)+"/domains", map[string]string{"host": field(r, "host"), "service": field(r, "service")})
	var out struct {
		Made bool   `json:"record_made"`
		Note string `json:"note"`
	}
	if code/100 != 2 || json.Unmarshal(b, &out) != nil {
		h.refuse(w, code, apiError(b))
		return
	}
	said := "Domain added; create the DNS record shown"
	if out.Made {
		said = "Domain added, and its DNS record made in Cloudflare"
	} else if out.Note != "" {
		said += ". " + sentence(out.Note)
	}
	h.done(w, said, "")
}

func (h *handler) startRun(w http.ResponseWriter, r *http.Request) {
	code, b := h.call(r, http.MethodPost, servicePath(r)+"/runs", map[string]string{"ref": field(r, "ref")})
	var out struct {
		ID string `json:"id"`
	}
	if code/100 != 2 || json.Unmarshal(b, &out) != nil {
		h.refuse(w, code, apiError(b))
		return
	}
	h.done(w, "Build started", "/app/runs/"+url.PathEscape(out.ID))
}

func (h *handler) removePasskey(w http.ResponseWriter, r *http.Request) {
	id, err := base64.RawURLEncoding.DecodeString(r.PathValue("id"))
	if err == nil {
		err = h.DB.RemovePasskey(r.Context(), id)
	}
	if err != nil {
		if !errors.Is(err, db.ErrLastPasskey) && !errors.Is(err, db.ErrNotFound) {
			h.Log.Error("remove passkey", "err", err)
		}
		h.refuse(w, http.StatusConflict, err.Error())
		return
	}
	h.audit(r, "passkey.remove", nil)
	h.done(w, "Passkey removed", "/app/settings")
}

// connectGitHub starts GitHub's app-manifest flow and goes to it.
func (h *handler) connectGitHub(w http.ResponseWriter, r *http.Request) {
	code, b := h.call(r, http.MethodGet, "/v1/github/manifest", nil)
	var out struct {
		SetupURL string `json:"setup_url"`
	}
	if code != http.StatusOK || json.Unmarshal(b, &out) != nil {
		h.refuse(w, http.StatusConflict, "GitHub is off: it cannot reach this server. Give the dashboard a public address, or set ZYPHRON_PUBLIC_URL")
		return
	}
	u := out.SetupURL
	if org := field(r, "org"); org != "" {
		u += "&org=" + url.QueryEscape(org)
	}
	h.done(w, "Opening GitHub", u)
}
