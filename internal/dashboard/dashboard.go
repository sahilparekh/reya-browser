// Package dashboard serves the web dashboard of the background service: the person at this
// machine sees the sessions, watches and takes over a session in the live view, answers agents'
// secret requests and keeps the vault. It is plain HTML, CSS and JavaScript embedded in the
// binary, served on the service's loopback listener under /ui, and it makes no request to any
// other host.
//
// It is the operator's channel. A browser gets in only with a one-time code made with the
// operator token (see auth.go); agent tokens, and bearer tokens of any kind, are refused on
// every route. Values typed into its forms go straight to the vault or to the waiting request,
// and no route ever returns a secret value.
package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/hitl/live"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/vault"
	"github.com/sahilparekh/reya-browser/internal/wsock"
)

// Prefix is where the dashboard is served.
const Prefix = "/ui"

// Backend is what the dashboard needs from the service (ServiceBackend adapts
// *runtime.Service).
type Backend interface {
	live.Source
	// Sessions describes every session, as the operator sees them.
	Sessions() []session.Info
	// Pause pauses a session as the operator; Resume ends any pause.
	Pause(ctx context.Context, id, reason string, private bool) (session.PauseInfo, error)
	Resume(ctx context.Context, id string) (session.PauseInfo, error)
	// Events returns a session's events after seq since, at most limit, and the next cursor.
	Events(id string, since uint64, limit int) ([]events.Event, uint64)
	// SecretRequests lists agents' open secret requests; ProvideSecret answers one.
	SecretRequests() []runtime.SecretRequest
	ProvideSecret(id string, value []byte, domains []string) (runtime.SecretRequest, string, error)
	// Vault returns the service's vault, or why there is none.
	Vault() (Vault, error)
	// SecretsSource names where secrets come from (vault, host, vault+host, off).
	SecretsSource() string
	// Thumbnail returns a small JPEG of a session's active tab.
	Thumbnail(ctx context.Context, id string) ([]byte, error)
	// Mask hides secret values in text.
	Mask(string) string
}

// Vault is the part of *vault.Vault the dashboard uses. Nothing in it returns a value.
type Vault interface {
	List(offset, limit int) ([]vault.Meta, int)
	Put(req vault.PutRequest) (vault.PutResult, error)
	UpdateScope(name string, s vault.ScopeUpdate, actor vault.Actor) (vault.Meta, error)
	Delete(name string, actor vault.Actor) error
	Status() vault.Status
}

// Options configure a Handler.
type Options struct {
	Backend Backend
	// Live configures the live view.
	Live live.Options
	// AllowRemote serves requests that came in on a listener that is not loopback.
	AllowRemote bool
	// LoginSameSite lets the sign-in link be followed from a page on the dashboard's own site
	// (Sec-Fetch-Site: same-site), not only opened directly.
	LoginSameSite bool
	// Version is shown in the page.
	Version string
	// Logger receives diagnostics. Request bodies are never logged.
	Logger *slog.Logger
	// Remote lists the sessions a front runs on its nodes (read-only here: each is managed on
	// its node, whose dashboard it links to). Nil for a service without nodes.
	Remote func() []RemoteSession
}

// RemoteSession is a session a front runs on one of its nodes.
type RemoteSession struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Tenant        string `json:"tenant"`
	Node          string `json:"node"`
	Dashboard     string `json:"dashboard_url,omitempty"`
	State         string `json:"state"`
	Paused        string `json:"paused,omitempty"`
	WaitingSecret bool   `json:"waiting_secret,omitempty"`
}

// Handler serves the dashboard under Prefix.
type Handler struct {
	o    Options
	b    Backend
	log  *slog.Logger
	auth *auth
	hub  *live.Hub
	mux  *http.ServeMux

	ctx    context.Context // ends at Close
	cancel context.CancelFunc
	wg     sync.WaitGroup
	wgMu   sync.Mutex
	closed bool

	thumbMu sync.Mutex
	thumbs  map[string]thumb
}

type thumb struct {
	jpeg []byte
	at   time.Time
}

// New returns a dashboard handler.
func New(o Options) *Handler {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Live.Mask == nil {
		o.Live.Mask = o.Backend.Mask
	}
	if o.Live.Logger == nil {
		o.Live.Logger = o.Logger
	}
	h := &Handler{o: o, b: o.Backend, log: o.Logger, auth: newAuth(), hub: live.New(o.Backend, o.Live),
		thumbs: map[string]thumb{}}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.routes()
	return h
}

// NewLogin makes a one-time sign-in code and returns the path that uses it (to put after
// http://host:port). next, when set, is a session the dashboard opens on.
func (h *Handler) NewLogin(next string) (path string, ttl time.Duration) {
	code := h.auth.newCode(next)
	return Prefix + "/login?code=" + url.QueryEscape(code), CodeTTL
}

// SignOutAll signs every browser out; it returns how many were signed in.
func (h *Handler) SignOutAll() int { return h.auth.signOutAll() }

// Close ends the live viewers and waits for them.
func (h *Handler) Close() {
	h.wgMu.Lock()
	h.closed = true
	h.wgMu.Unlock()
	h.cancel()
	h.hub.Close()
	h.wg.Wait()
}

// Hub returns the live view hub.
func (h *Handler) Hub() *live.Hub { return h.hub }

// csp is the Content-Security-Policy of every dashboard response: nothing but the dashboard's
// own scripts, styles, connections and replay player (see player.go, which has a policy of its
// own).
func csp(r *http.Request) string {
	ws := "ws://"
	if isSecure(r) {
		ws = "wss://"
	}
	return "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob: data:; " +
		"connect-src 'self' " + ws + r.Host + "; frame-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
}

type secureKey struct{}

// WithSecure marks a request that reached the service over HTTPS before it got to the listener:
// through a trusted proxy that terminated TLS. The API server marks such requests.
func WithSecure(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), secureKey{}, true))
}

// isSecure reports whether the browser reached the dashboard over HTTPS.
func isSecure(r *http.Request) bool {
	v, _ := r.Context().Value(secureKey{}).(bool)
	return r.TLS != nil || v
}

// ServeHTTP applies the dashboard's guards, then routes the request. The caller (the API
// server) has already refused a Host that is not this machine's.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("Content-Security-Policy", csp(r))
	hd.Set("X-Frame-Options", "DENY")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Cross-Origin-Opener-Policy", "same-origin")
	hd.Set("Cross-Origin-Resource-Policy", "same-origin")
	hd.Set("X-Content-Type-Options", "nosniff")
	switch {
	case !h.o.AllowRemote && !isLoopbackConn(r):
		h.fail(w, http.StatusForbidden, "DASHBOARD_LOCAL_ONLY", "the dashboard is served on this machine only",
			"Open it on the machine that runs the service, or set dashboard.allow_remote.")
		return
	case len(r.Header.Values("Authorization")) > 0:
		// Tokens are for programs. The dashboard is opened with a sign-in link, never a token.
		h.fail(w, http.StatusForbidden, "DASHBOARD_NO_TOKENS", "the dashboard takes no bearer token",
			"Open the link `reya-browser dashboard` gives you.")
		return
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) routes() {
	m := http.NewServeMux()
	m.HandleFunc("GET "+Prefix, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, Prefix+"/", http.StatusFound)
	})
	m.HandleFunc("GET "+Prefix+"/{$}", h.page("index.html"))
	m.HandleFunc("GET "+Prefix+"/assets/{file}", h.asset)
	m.HandleFunc("GET "+Prefix+"/login", h.login)
	m.HandleFunc("GET "+Prefix+"/player", h.player)

	api := func(pattern string, fn http.HandlerFunc) { m.HandleFunc(pattern, h.guardAPI(fn)) }
	api("GET "+Prefix+"/api/me", h.me)
	api("POST "+Prefix+"/api/logout", h.logout)
	api("GET "+Prefix+"/api/sessions", h.listSessions)
	api("GET "+Prefix+"/api/sessions/{id}", h.getSession)
	api("POST "+Prefix+"/api/sessions/{id}/pause", h.pauseSession)
	api("POST "+Prefix+"/api/sessions/{id}/resume", h.resumeSession)
	api("GET "+Prefix+"/api/sessions/{id}/events", h.sessionEvents)
	api("GET "+Prefix+"/api/sessions/{id}/thumb", h.thumbnail)
	api("GET "+Prefix+"/api/sessions/{id}/actions", h.sessionActions)
	api("GET "+Prefix+"/api/sessions/{id}/actions/thumbs/{file}", h.actionThumb)
	api("GET "+Prefix+"/api/sessions/{id}/recording", h.domStatus)
	api("POST "+Prefix+"/api/sessions/{id}/recording", h.setDOM)
	api("GET "+Prefix+"/api/sessions/{id}/dom", h.sessionDOM)
	api("GET "+Prefix+"/api/secret-requests", h.listRequests)
	api("POST "+Prefix+"/api/secret-requests/{id}", h.provide)
	api("GET "+Prefix+"/api/vault", h.listVault)
	api("PUT "+Prefix+"/api/vault/{name}", h.putVault)
	api("DELETE "+Prefix+"/api/vault/{name}", h.deleteVault)
	m.HandleFunc("GET "+Prefix+"/ws/sessions/{id}/live", h.liveView)
	m.HandleFunc(Prefix+"/", func(w http.ResponseWriter, r *http.Request) {
		h.fail(w, http.StatusNotFound, "ROUTE_NOT_FOUND", "no dashboard route "+r.URL.Path, "")
	})
	h.mux = m
}

// guardAPI admits an API request: the dashboard cookie, from the dashboard's own pages. A
// request that changes something must also carry the dashboard's Origin and X-Reya-UI.
func (h *Handler) guardAPI(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if fs := fetchSite(r); fs != "" && fs != "same-origin" {
			h.fail(w, http.StatusForbidden, "FORBIDDEN_ORIGIN", "requests from other sites are refused", "")
			return
		}
		if !apiDestOK(r) {
			h.fail(w, http.StatusForbidden, "FORBIDDEN_ORIGIN", "the dashboard API is not loaded as "+r.Header.Get("Sec-Fetch-Dest"), "")
			return
		}
		mutating := r.Method != http.MethodGet && r.Method != http.MethodHead
		if mutating && (!sameOrigin(r) || r.Header.Get(UIHeader) != "1") {
			h.fail(w, http.StatusForbidden, "FORBIDDEN_ORIGIN", "this request did not come from the dashboard", "")
			return
		}
		if !mutating && len(r.Header.Values("Origin")) > 0 && !sameOrigin(r) {
			h.fail(w, http.StatusForbidden, "FORBIDDEN_ORIGIN", "requests from other sites are refused", "")
			return
		}
		if !h.auth.check(r) {
			h.fail(w, http.StatusUnauthorized, "SIGNED_OUT", "this browser is not signed in to the dashboard",
				"Run `reya-browser dashboard` on this machine and open the link it gives.")
			return
		}
		fn(w, r)
	}
}

// login trades a one-time code for the dashboard cookie, then sends the browser on to a URL
// without the code.
func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	switch site := fetchSite(r); {
	case site == "", site == "none", site == "same-origin":
	case site == "same-site" && h.o.LoginSameSite:
		// A page on this host's own site (dashboard.login_same_site), such as the operator's
		// program on another port, which shows the person the link.
	default:
		// A link on another site must not sign this browser in to someone else's dashboard.
		h.signedOutPage(w, http.StatusForbidden, "Open the sign-in link directly, not from another web page.")
		return
	}
	cookie, next, ok := h.auth.useCode(r.URL.Query().Get("code"))
	if !ok {
		h.signedOutPage(w, http.StatusUnauthorized, "This sign-in link was used already or has expired.")
		return
	}
	// Over HTTPS the cookie is Secure: a browser then never sends it over plain HTTP.
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: cookie, Path: Prefix, HttpOnly: true, Secure: isSecure(r),
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionMax / time.Second)})
	h.log.Info("a browser signed in to the dashboard")
	to := Prefix + "/"
	if next != "" {
		to += "#/s/" + url.PathEscape(next)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	h.auth.signOut(r)
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: Prefix, HttpOnly: true, Secure: isSecure(r),
		SameSite: http.SameSiteStrictMode, MaxAge: -1})
	h.ok(w, map[string]any{"signed_out": true})
}

// liveView opens the live view of a session's tab. Only a signed-in dashboard page of this
// origin may open it.
func (h *Handler) liveView(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) || (fetchSite(r) != "" && fetchSite(r) != "same-origin") {
		h.fail(w, http.StatusForbidden, "FORBIDDEN_ORIGIN", "the live view opens only from the dashboard", "")
		return
	}
	if !h.auth.check(r) {
		h.fail(w, http.StatusUnauthorized, "SIGNED_OUT", "this browser is not signed in to the dashboard", "")
		return
	}
	if !wsock.IsUpgrade(r) {
		h.fail(w, http.StatusBadRequest, "BAD_REQUEST", "the live view is a WebSocket", "")
		return
	}
	info, ok := h.findSession(r.PathValue("id"))
	if !ok {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "there is no session "+quote(r.PathValue("id")), "")
		return
	}
	h.wgMu.Lock()
	if h.closed {
		h.wgMu.Unlock()
		h.fail(w, http.StatusServiceUnavailable, "STOPPING", "the service is stopping", "")
		return
	}
	h.wg.Add(1)
	h.wgMu.Unlock()
	defer h.wg.Done()
	conn, err := wsock.Accept(w, r)
	if err != nil {
		return
	}
	h.hub.Serve(h.ctx, conn, info.ID, r.URL.Query().Get("tab"))
}

func (h *Handler) findSession(ref string) (session.Info, bool) {
	list := h.b.Sessions()
	for _, i := range list {
		if i.ID == ref {
			return i, true
		}
	}
	for _, i := range list {
		if strings.EqualFold(i.Name, ref) {
			return i, true
		}
	}
	return session.Info{}, false
}

// ---- responses ----

// ok writes a successful JSON answer. Text in it is masked: page titles and addresses may hold
// secret values, and the dashboard can be on a shared screen.
func (h *Handler) ok(w http.ResponseWriter, data any) {
	h.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
}

func (h *Handler) fail(w http.ResponseWriter, status int, code, msg, hint string) {
	e := map[string]string{"code": code, "message": msg}
	if hint != "" {
		e["hint"] = hint
	}
	h.writeJSON(w, status, map[string]any{"ok": false, "error": e})
}

func (h *Handler) writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(`{"ok":false,"error":{"code":"INTERNAL","message":"the answer could not be encoded"}}`)
		status = http.StatusInternalServerError
	}
	body := h.b.Mask(string(b))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = fmt.Fprintln(w, body)
}

// quote quotes a caller-supplied name for a message, cut to a readable length.
func quote(s string) string {
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80]) + "…"
	}
	return fmt.Sprintf("%q", s)
}
