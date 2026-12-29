// Package web is what a browser sees: the public landing page, the login page
// and, behind it, the dashboard. Pages are rendered here; every change goes
// through the API's own handlers, so the dashboard and the CLI follow the same
// rules and leave the same audit log.
package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/explain"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/github"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/mailconf"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/dnsconn"
)

//go:embed templates/*.html
var templateFiles embed.FS

// static is built from web/ (npm run build) and committed, so building
// Zyphron needs no Node.
//
//go:embed static
var staticFiles embed.FS

// Config configures the pages.
type Config struct {
	DB   *db.DB
	API  http.Handler // changes, and every path that is not a page
	Base compile.Base
	// URL is where the owner opens the dashboard; passkeys are bound to its
	// host. AlsoURLs answer too (zyphron.<domain> next to <domain>).
	URL      string
	AlsoURLs []string
	// NoLanding sends / to the login page instead of showing the landing page.
	NoLanding bool
	Lite      bool             // no builds: image deploys only
	GitHub    *github.Settings // nil: GitHub is off
	DNS       *dnsconn.Conn    // nil: Cloudflare cannot be connected
	Email     *mailconf.Store  // nil: email cannot be set up here
	Explain   *explain.Store   // nil: no language model can be connected
	// AllocatableMB is the memory apps may be given in all (0: unknown).
	AllocatableMB int
	// Done ends open streams, so a stopping server does not wait for them.
	Done <-chan struct{}
	Log  *slog.Logger
}

type handler struct {
	Config
	wa     *webauthn.WebAuthn
	seal   *sealer
	pages  map[string]*template.Template
	secure bool              // cookies need HTTPS
	assets map[string]string // name to hash
	zipped map[string][]byte // CSS and JavaScript, compressed once

	backupMu    sync.Mutex // for the setup guide
	backupSet   bool
	backupAsked time.Time

	statusMu   sync.Mutex
	statusKept map[string]keptStatus
}

// DefaultURL is where an install's dashboard answers unless told otherwise:
// its base domain, its own project's name on the quick start, or this machine.
func DefaultURL(b compile.Base, listen string) string {
	switch {
	case b.Domain != "" && b.Domain != "localhost":
		return "https://" + b.Domain
	case b.Domain == "" && b.PublicIP.IsValid():
		return "https://" + b.Host("zyphron")
	}
	_, port, ok := strings.Cut(listen, ":")
	if !ok || port == "" {
		port = "7800"
	}
	return "http://localhost:" + port
}

// New returns the server's whole HTTP handler: pages, then the API.
func New(cfg Config) (http.Handler, error) {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("dashboard URL %q: want https://host", cfg.URL)
	}
	// Browsers allow passkeys over HTTPS, and on localhost.
	if u.Scheme != "https" && (u.Scheme != "http" || u.Hostname() != "localhost") {
		return nil, fmt.Errorf("dashboard URL %q: passkeys need https (or http://localhost through an SSH tunnel)", cfg.URL)
	}
	h := &handler{Config: cfg, secure: u.Scheme == "https", assets: map[string]string{}, zipped: map[string][]byte{}}
	h.wa, err = webauthn.New(&webauthn.Config{RPID: u.Hostname(), RPDisplayName: "Zyphron",
		RPOrigins: append([]string{u.Scheme + "://" + u.Host}, cfg.AlsoURLs...),
		AuthenticatorSelection: protocol.AuthenticatorSelection{ResidentKey: protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired}})
	if err != nil {
		return nil, fmt.Errorf("passkeys: %w", err)
	}
	if h.seal, err = newSealer(); err != nil {
		return nil, err
	}
	if err := h.loadAssets(); err != nil {
		return nil, err
	}
	if err := h.parse(); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.Handle("/", cfg.API)
	mux.HandleFunc("GET /{$}", h.landing)
	mux.HandleFunc("GET /static/{path...}", h.static)
	mux.HandleFunc("GET /install.sh", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://raw.githubusercontent.com/MeghVyas3132/Zyphron-OSS/main/install.sh", http.StatusFound)
	})
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("User-agent: *\nAllow: /$\nDisallow: /\n"))
	})

	mux.HandleFunc("GET /status/{p}", h.status)
	mux.HandleFunc("GET /login", h.loginPage)
	mux.HandleFunc("POST /login/begin", h.loginBegin)
	mux.HandleFunc("POST /login/finish", h.loginFinish)
	mux.HandleFunc("GET /passkey/{token}", h.linkPage)
	mux.HandleFunc("POST /passkey/{token}/begin", h.linkBegin)
	mux.HandleFunc("POST /passkey/{token}/finish", h.linkFinish)

	app := http.NewServeMux()
	app.HandleFunc("GET /app/{$}", h.overview)
	app.HandleFunc("GET /app/projects/{p}", h.project)
	app.HandleFunc("GET /app/projects/{p}/{s}", h.service)
	app.HandleFunc("GET /app/runs", h.runs)
	app.HandleFunc("GET /app/runs/{id}", h.run)
	app.HandleFunc("GET /app/runs/{id}/logs", h.runLogs)
	app.HandleFunc("GET /app/activity", h.activity)
	app.HandleFunc("GET /app/incidents", h.incidents)
	app.HandleFunc("GET /app/settings", h.settings)
	app.HandleFunc("GET /app/stream", h.stream)
	app.HandleFunc("GET /app/server", h.machine)
	app.HandleFunc("GET /app/ask", h.askPage)
	app.HandleFunc("GET /app/existing", h.existing)
	app.HandleFunc("GET /app/existing/{app}", h.existingApp)
	app.HandleFunc("GET /app/backups", h.backups)
	app.HandleFunc("POST /app/backups/recovery", h.recovery)
	app.HandleFunc("GET /app/containers/{name}", h.container)
	app.HandleFunc("GET /app/logs", h.logs)
	app.HandleFunc("GET /app/logs/stream", h.logStream)
	h.mountActions(app)
	app.HandleFunc("/app/", func(w http.ResponseWriter, r *http.Request) { h.notFound(w, r, "There is no page here.") })
	mux.Handle("/app/", h.session(app))
	mux.HandleFunc("GET /app", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/app/", http.StatusSeeOther) })

	// Browsers say where a request comes from: a page on another site can not
	// make the owner's browser change anything. Clients without a browser (the
	// CLI, the agent, GitHub's webhooks) send neither header and pass.
	return http.NewCrossOriginProtection().Handler(mux), nil
}

func (h *handler) loadAssets() error {
	return fs.WalkDir(staticFiles, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := staticFiles.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		name := strings.TrimPrefix(p, "static/")
		h.assets[name] = hex.EncodeToString(sum[:6])
		if strings.HasSuffix(name, ".css") || strings.HasSuffix(name, ".js") {
			var z bytes.Buffer
			gz := gzip.NewWriter(&z)
			if _, err := gz.Write(b); err != nil {
				return err
			}
			if err := gz.Close(); err != nil {
				return err
			}
			h.zipped[name] = z.Bytes()
		}
		return nil
	})
}

// static serves an asset; one asked for by its hash never changes.
func (h *handler) static(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("path")
	sum, ok := h.assets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Etag", `"`+sum+`"`)
	if r.URL.Query().Get("v") == sum {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600") // fonts, named from the CSS
	}
	if z, ok := h.zipped[name]; ok {
		w.Header().Set("Vary", "Accept-Encoding")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && r.Header.Get("Range") == "" {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
			w.Header().Set("Etag", `"`+sum+`-gz"`)
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(z))
			return
		}
	}
	http.ServeFileFS(w, r, staticFiles, "static/"+name) //nolint:gosec // name is one of the embedded assets
}

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; " +
	"connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// render writes a page. Only the landing page may be indexed or cached.
func (h *handler) render(w http.ResponseWriter, code int, name string, data any) {
	var b strings.Builder
	if err := h.pages[name].ExecuteTemplate(&b, "layout", data); err != nil {
		h.Log.Error("render", "page", name, "err", err)
		http.Error(w, "This page could not be shown; the server's log says why.", http.StatusInternalServerError)
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", "text/html; charset=utf-8")
	hd.Set("Content-Security-Policy", csp)
	hd.Set("Referrer-Policy", "same-origin")
	hd.Set("X-Content-Type-Options", "nosniff")
	if h.secure {
		hd.Set("Strict-Transport-Security", "max-age=31536000")
	}
	if name == "landing" {
		hd.Set("Cache-Control", "public, max-age=300")
	} else {
		hd.Set("Cache-Control", "no-store")
		hd.Set("X-Robots-Tag", "noindex, nofollow")
	}
	w.WriteHeader(code)
	_, _ = w.Write([]byte(b.String()))
}

func (h *handler) landing(w http.ResponseWriter, r *http.Request) {
	if h.NoLanding {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	h.render(w, http.StatusOK, "landing", nil)
}

func (h *handler) notFound(w http.ResponseWriter, _ *http.Request, msg string) {
	h.render(w, http.StatusNotFound, "notfound", page{Title: "Not found", Data: msg})
}

// oops logs err and shows the owner what failed.
func (h *handler) oops(w http.ResponseWriter, what string, err error) {
	h.Log.Error(what, "err", err)
	h.render(w, http.StatusInternalServerError, "notfound", page{Title: "Something failed",
		Data: "Zyphron could not " + what + ": " + err.Error()})
}

// streamCheck is how soon an open stream ends after its session did.
var streamCheck = 5 * time.Second

// streamContext ends with the request, with the session or with the server.
func (h *handler) streamContext(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	session := h.cookie(r, sessionCookie)
	go func() {
		defer cancel()
		check := time.NewTicker(streamCheck)
		defer check.Stop()
		for {
			select {
			case <-h.Done: // nil in tests: never
				return
			case <-ctx.Done():
				return
			case <-check.C:
				if ok, err := h.DB.SessionValid(ctx, session); err == nil && !ok {
					return
				}
			}
		}
	}()
	return ctx, cancel
}
