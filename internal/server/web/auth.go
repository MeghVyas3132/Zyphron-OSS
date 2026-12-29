package web

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/db"
)

// owner is the install's one user.
type owner struct{ creds []webauthn.Credential }

var ownerHandle = []byte("zyphron-owner")

func (owner) WebAuthnID() []byte                           { return ownerHandle }
func (owner) WebAuthnName() string                         { return "owner" }
func (owner) WebAuthnDisplayName() string                  { return "Zyphron owner" }
func (o owner) WebAuthnCredentials() []webauthn.Credential { return o.creds }

func (h *handler) owner(ctx context.Context) (owner, error) {
	keys, err := h.DB.Passkeys(ctx)
	if err != nil {
		return owner{}, err
	}
	var o owner
	for _, k := range keys {
		var c webauthn.Credential
		if err := json.Unmarshal(k.Credential, &c); err != nil {
			return o, err
		}
		o.creds = append(o.creds, c)
	}
	return o, nil
}

// sealer keeps a login attempt's challenge in the browser's own cookie,
// encrypted, so strangers who start logins cost the server nothing. The key
// lives as long as the process; a restart only means trying again.
type sealer struct {
	aead cipher.AEAD
	mu   sync.Mutex
	used map[string]time.Time // challenges that succeeded: none works twice
}

const ceremonyTTL = 5 * time.Minute

func newSealer() (*sealer, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	return &sealer{aead: aead, used: map[string]time.Time{}}, err
}

type ceremony struct {
	Purpose string               `json:"p"` // "login", "link:<token>" or "session"
	Expires time.Time            `json:"e"`
	Session webauthn.SessionData `json:"s"`
}

func (s *sealer) seal(c ceremony) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, b, nil)), nil
}

func (s *sealer) open(v, purpose string) (webauthn.SessionData, error) {
	var c ceremony
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || len(b) < s.aead.NonceSize() {
		return c.Session, errExpired
	}
	plain, err := s.aead.Open(nil, b[:s.aead.NonceSize()], b[s.aead.NonceSize():], nil)
	if err != nil || json.Unmarshal(plain, &c) != nil || c.Purpose != purpose || time.Now().After(c.Expires) {
		return webauthn.SessionData{}, errExpired
	}
	return c.Session, nil
}

// use marks a challenge as spent; false if it already was.
func (s *sealer) use(challenge string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, at := range s.used {
		if time.Since(at) > ceremonyTTL {
			delete(s.used, k)
		}
	}
	if _, ok := s.used[challenge]; ok {
		return false
	}
	s.used[challenge] = time.Now()
	return true
}

var errExpired = errors.New("this attempt has expired; try again")

// cookieName: a __Host- cookie can not be set by a project's subdomain.
func (h *handler) cookieName(name string) string {
	if h.secure {
		return "__Host-" + name
	}
	return name
}

func (h *handler) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	c := &http.Cookie{Name: h.cookieName(name), Value: value, Path: "/", HttpOnly: true, Secure: h.secure, //nolint:gosec // plain HTTP only on localhost
		SameSite: http.SameSiteLaxMode, MaxAge: int(maxAge.Seconds())}
	if value == "" {
		c.MaxAge = -1
	}
	http.SetCookie(w, c)
}

func (h *handler) cookie(r *http.Request, name string) string {
	c, err := r.Cookie(h.cookieName(name))
	if err != nil {
		return ""
	}
	return c.Value
}

const (
	sessionCookie  = "zyphron"
	ceremonyCookie = "zyphron_passkey"
)

// session lets the owner through and sends everyone else to the login page,
// whatever they asked for: the answer says nothing about what exists.
func (h *handler) session(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := h.cookie(r, sessionCookie); v != "" {
			ok, err := h.DB.SessionValid(r.Context(), v)
			if err != nil {
				if r.Context().Err() == nil { // else the browser left
					h.Log.Error("check a session", "err", err)
				}
				http.Error(w, "Zyphron cannot read its database right now. Try again in a minute.", http.StatusServiceUnavailable)
				return
			}
			if ok {
				next.ServeHTTP(w, r)
				return
			}
		}
		to := "/login"
		if r.Method == http.MethodGet && r.URL.Path != "/app/" && r.URL.Path != "/app/stream" {
			to += "?next=" + url.QueryEscape(r.URL.RequestURI())
		}
		if r.Header.Get("HX-Request") != "" {
			w.Header().Set("HX-Redirect", "/login")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	})
}

// nextPage is where a login goes: a dashboard page, never another site.
func nextPage(next string) string {
	u, err := url.Parse(next)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/app/") || strings.ContainsAny(next, "\\\r\n") {
		return "/app/"
	}
	return u.RequestURI()
}

func (h *handler) loginPage(w http.ResponseWriter, r *http.Request) {
	if v := h.cookie(r, sessionCookie); v != "" {
		if ok, _ := h.DB.SessionValid(r.Context(), v); ok {
			http.Redirect(w, r, nextPage(r.URL.Query().Get("next")), http.StatusSeeOther) //nolint:gosec // nextPage allows only /app/
			return
		}
	}
	h.render(w, http.StatusOK, "login", page{Title: "Log in", Data: nextPage(r.URL.Query().Get("next"))})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (h *handler) startCeremony(w http.ResponseWriter, purpose string, s *webauthn.SessionData, options any) {
	v, err := h.seal.seal(ceremony{Purpose: purpose, Expires: time.Now().Add(ceremonyTTL), Session: *s})
	if err != nil {
		h.Log.Error("seal passkey challenge", "err", err)
		jsonError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.setCookie(w, ceremonyCookie, v, ceremonyTTL)
	writeJSON(w, http.StatusOK, options)
}

func (h *handler) loginBegin(w http.ResponseWriter, _ *http.Request) {
	opts, s, err := h.wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		h.Log.Error("begin login", "err", err)
		jsonError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.startCeremony(w, "login", s, opts)
}

func (h *handler) loginFinish(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	const refused = "This passkey does not open this Zyphron."
	s, err := h.seal.open(h.cookie(r, ceremonyCookie), "login")
	h.setCookie(w, ceremonyCookie, "", 0)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "That took too long. Try again.")
		return
	}
	cred, err := h.wa.FinishDiscoverableLogin(func(_, handle []byte) (webauthn.User, error) {
		if string(handle) != string(ownerHandle) {
			return nil, errors.New("not this install's owner")
		}
		return h.owner(r.Context())
	}, s, r)
	if err != nil || !h.seal.use(s.Challenge) {
		h.Log.Warn("login refused", "err", err)
		jsonError(w, http.StatusUnauthorized, refused)
		return
	}
	if cred.Authenticator.CloneWarning {
		h.Log.Warn("login refused: the passkey's counter went backwards; it may have been copied")
		jsonError(w, http.StatusUnauthorized, refused)
		return
	}
	if h.login(w, r, cred) {
		writeJSON(w, http.StatusOK, map[string]string{"next": nextPage(r.URL.Query().Get("next"))})
	}
}

// login opens a session for cred and sets its cookie.
func (h *handler) login(w http.ResponseWriter, r *http.Request, cred *webauthn.Credential) bool {
	b, err := json.Marshal(cred)
	var v string
	if err == nil {
		v, err = h.DB.OpenSession(r.Context(), cred.ID, b)
	}
	if err != nil {
		h.Log.Error("open session", "err", err)
		jsonError(w, http.StatusInternalServerError, "internal error")
		return false
	}
	h.audit(r, "login", nil)
	h.setCookie(w, sessionCookie, v, db.SessionMax)
	return true
}

func (h *handler) audit(r *http.Request, action string, detail any) {
	if err := h.DB.Audit(r.Context(), "owner", action, detail); err != nil {
		h.Log.Error("audit", "err", err)
	}
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request) {
	if err := h.DB.CloseSession(r.Context(), h.cookie(r, sessionCookie)); err != nil {
		h.oops(w, "log out", err)
		return
	}
	h.setCookie(w, sessionCookie, "", 0)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- adding a passkey ----

func (h *handler) linkOK(w http.ResponseWriter, r *http.Request) bool {
	ok, err := h.DB.PasskeyLinkValid(r.Context(), r.PathValue("token"))
	if err != nil {
		h.Log.Error("passkey link", "err", err)
	}
	if !ok || err != nil {
		http.NotFound(w, r)
		return false
	}
	return true
}

func (h *handler) linkPage(w http.ResponseWriter, r *http.Request) {
	if h.linkOK(w, r) {
		h.render(w, http.StatusOK, "passkey", page{Title: "Add a passkey", Data: r.URL.Path})
	}
}

func (h *handler) linkBegin(w http.ResponseWriter, r *http.Request) {
	if h.linkOK(w, r) {
		h.beginPasskey(w, r, "link:"+r.PathValue("token"))
	}
}

func (h *handler) linkFinish(w http.ResponseWriter, r *http.Request) {
	if !h.linkOK(w, r) {
		return
	}
	cred, ok := h.finishPasskey(w, r, "link:"+r.PathValue("token"), r.PathValue("token"))
	if ok && h.login(w, r, cred) {
		writeJSON(w, http.StatusOK, map[string]string{"next": "/app/"})
	}
}

func (h *handler) beginPasskey(w http.ResponseWriter, r *http.Request, purpose string) {
	o, err := h.owner(r.Context())
	if err != nil {
		h.Log.Error("passkeys", "err", err)
		jsonError(w, http.StatusInternalServerError, "internal error")
		return
	}
	var have []protocol.CredentialDescriptor
	for _, c := range o.creds {
		have = append(have, c.Descriptor())
	}
	opts, s, err := h.wa.BeginRegistration(o, webauthn.WithExclusions(have))
	if err != nil {
		h.Log.Error("begin passkey", "err", err)
		jsonError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.startCeremony(w, purpose, s, opts)
}

// finishPasskey stores the new passkey, using up link when there is one.
func (h *handler) finishPasskey(w http.ResponseWriter, r *http.Request, purpose, link string) (*webauthn.Credential, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	s, err := h.seal.open(h.cookie(r, ceremonyCookie), purpose)
	h.setCookie(w, ceremonyCookie, "", 0)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "That took too long. Try again.")
		return nil, false
	}
	cred, err := h.wa.FinishRegistration(owner{}, s, r)
	if err != nil {
		h.Log.Warn("passkey refused", "err", err)
		jsonError(w, http.StatusBadRequest, "The browser's answer could not be verified. Open the dashboard at "+h.URL+" and try again.")
		return nil, false
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = "Passkey"
	}
	if rs := []rune(name); len(rs) > 60 {
		name = string(rs[:60])
	}
	b, err := json.Marshal(cred)
	if err == nil {
		err = h.DB.AddPasskey(r.Context(), db.Passkey{ID: cred.ID, Name: name, Credential: b}, link)
	}
	if errors.Is(err, db.ErrNotFound) {
		jsonError(w, http.StatusGone, "This link has been used. Print a new one on the server.")
		return nil, false
	}
	if err != nil {
		h.Log.Error("store passkey", "err", err)
		jsonError(w, http.StatusInternalServerError, "The passkey could not be stored; the server's log says why.")
		return nil, false
	}
	h.audit(r, "passkey.add", map[string]string{"name": name})
	return cred, true
}
