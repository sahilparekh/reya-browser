package dashboard

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/rrweb"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// The DOM recording player. A recording is the markup of pages the agent visited, so it is never
// rendered in the dashboard's own document. The session page embeds /ui/player in a sandboxed
// iframe, and the dashboard fetches the events and hands them over with postMessage. The player
// (the vendored rrweb replayer) rebuilds each page in an inner iframe that rrweb sandboxes with
// allow-same-origin only, so nothing in a recording runs: no script, event handler or javascript:
// URL. The player's policy, which that inner document inherits, allows no fetch, frame, form or
// base URL; images and fonts only as data: URLs; and scripts only by a nonce new with every load
// of the player, which only its own two script elements carry (so a recorded preload of a
// dashboard URL as a script is refused too). A policy does not govern everything a browser may
// fetch by itself: resource hints (link rel=preconnect, dns-prefetch, prefetch, prerender and the
// like) and meta http-equiv are taken out of recordings when they are stored and again by the
// player (for recordings stored before), and the player is served with X-DNS-Prefetch-Control:
// off. The API refuses requests whose Sec-Fetch-Dest is not what the dashboard itself makes.
//
// The player is not given an opaque origin: rrweb builds the page by reaching into its inner
// frame, which a document with an opaque origin cannot do (its frames get opaque origins of their
// own). The recorded markup is inert instead: it never runs as script in any origin, and the
// dashboard's cookie is HttpOnly.

// playerCSP is the Content-Security-Policy of the player page, for a script nonce.
func playerCSP(nonce string) string {
	return "default-src 'none'; script-src 'nonce-" + nonce + "'; style-src 'unsafe-inline'; img-src data:; font-src data:; " +
		"frame-src 'none'; frame-ancestors 'self'; base-uri 'none'; form-action 'none'; sandbox allow-scripts allow-same-origin"
}

// nonceMark stands for the nonce in the stored player page.
const nonceMark = "@NONCE@"

func newNonce() string {
	var b [18]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// apiDestOK reports whether an API request's Sec-Fetch-Dest is one the dashboard's own pages
// make: fetches, and images and pages for the screenshots. A recording replayed in the player
// (same origin) that gets the browser to load an API URL as a script, style sheet, frame or
// anything else is refused.
func apiDestOK(r *http.Request) bool {
	switch d := r.Header.Get("Sec-Fetch-Dest"); d {
	case "", "empty":
		return true
	case "image", "document":
		p := r.URL.Path
		return strings.HasSuffix(p, "/thumb") && d == "image" || strings.Contains(p, "/actions/thumbs/")
	}
	return false
}

var (
	playerOnce sync.Once
	playerPage asset
	replayJS   asset
	playerErr  error
)

func loadPlayer() {
	playerOnce.Do(func() {
		css, err := rrweb.ReplayCSS()
		if err != nil {
			playerErr = err
			return
		}
		js, err := rrweb.ReplayScript()
		if err != nil {
			playerErr = err
			return
		}
		page := []byte(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="referrer" content="no-referrer">` +
			`<title>Replay</title><style>` + string(css) + playerStyle + `</style></head><body>` +
			`<div id="bar"><button id="play" type="button" disabled>Play</button><input id="seek" type="range" min="0" max="0" value="0" disabled>` +
			`<select id="speed"><option value="1">1x</option><option value="2">2x</option><option value="4">4x</option><option value="8">8x</option></select>` +
			`<span id="time">Choose a tab and load its recording.</span></div><div id="stage"></div>` +
			`<script nonce="` + nonceMark + `" src="` + Prefix + `/assets/rrweb-replay.js"></script>` +
			`<script nonce="` + nonceMark + `" src="` + Prefix + `/assets/player.js"></script></body></html>`)
		playerPage = newAsset(page, "text/html; charset=utf-8")
		replayJS = newAsset(js, "text/javascript; charset=utf-8")
	})
}

const playerStyle = `
html,body{margin:0;background:#1b1d21;color:#d8dadf;font:13px system-ui,sans-serif}
#bar{display:flex;gap:8px;align-items:center;padding:6px 8px}
#seek{flex:1}
#stage{position:relative;overflow:hidden;background:#fff}
#stage .replayer-wrapper{transform-origin:0 0}
#stage iframe{border:0;pointer-events:none}
`

func newAsset(b []byte, ctype string) asset {
	sum := sha256.Sum256(b)
	return asset{body: b, ctype: ctype, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
}

// player serves the player page with its own policy.
func (h *Handler) player(w http.ResponseWriter, r *http.Request) {
	loadPlayer()
	if playerErr != nil {
		h.fail(w, http.StatusInternalServerError, "PLAYER_UNAVAILABLE", "the replay player could not be loaded", "")
		return
	}
	nonce := newNonce()
	hd := w.Header()
	hd.Set("Content-Security-Policy", playerCSP(nonce))
	hd.Set("X-Frame-Options", "SAMEORIGIN")
	hd.Set("X-DNS-Prefetch-Control", "off")
	hd.Set("Content-Type", playerPage.ctype)
	hd.Set("Cache-Control", "no-store")
	_, _ = w.Write(bytes.ReplaceAll(playerPage.body, []byte(nonceMark), []byte(nonce)))
}

// replayScript serves the vendored rrweb replayer.
func (h *Handler) replayScript(w http.ResponseWriter, r *http.Request) {
	loadPlayer()
	if playerErr != nil {
		h.fail(w, http.StatusInternalServerError, "PLAYER_UNAVAILABLE", "the replay player could not be loaded", "")
		return
	}
	h.writeAsset(w, r, replayJS)
}

func (h *Handler) writeAsset(w http.ResponseWriter, r *http.Request, a asset) {
	w.Header().Set("Content-Type", a.ctype)
	w.Header().Set("ETag", a.etag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == a.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(a.body)
}

// DOMLog is implemented by a Backend that keeps DOM recordings; the session page then offers the
// player and the switch. Batches were masked when they were stored and are masked again on read.
type DOMLog interface {
	// DOMRecording returns a session's DOM recording state.
	DOMRecording(id string) (runtime.DOMRecording, error)
	// SetDOMRecording turns a running session's DOM recording on or off.
	SetDOMRecording(ctx context.Context, id string, on bool) (runtime.DOMRecording, error)
	// DOM reads a session's DOM recording.
	DOM(id string, q record.DOMQuery) (record.DOMPage, error)
}

func (h *Handler) domLog(w http.ResponseWriter, r *http.Request) (DOMLog, session.Info, bool) {
	dl, ok := h.b.(DOMLog)
	if !ok {
		h.fail(w, http.StatusNotFound, string(record.CodeUnavailable), "this service keeps no DOM recordings", "")
		return nil, session.Info{}, false
	}
	info, ok := h.findSession(r.PathValue("id"))
	if !ok {
		h.fail(w, http.StatusNotFound, string(session.CodeNotFound), "there is no session "+quote(r.PathValue("id")), "")
		return nil, session.Info{}, false
	}
	return dl, info, true
}

func (h *Handler) domStatus(w http.ResponseWriter, r *http.Request) {
	dl, info, ok := h.domLog(w, r)
	if !ok {
		return
	}
	st, err := dl.DOMRecording(info.ID)
	if err != nil {
		h.failErr(w, err)
		return
	}
	h.ok(w, st)
}

func (h *Handler) setDOM(w http.ResponseWriter, r *http.Request) {
	dl, info, ok := h.domLog(w, r)
	if !ok {
		return
	}
	var body struct {
		DOM *bool `json:"dom"`
	}
	if !h.readJSON(w, r, 1<<10, &body) {
		return
	}
	if body.DOM == nil {
		h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", `the body must be {"dom": true} or {"dom": false}`, "")
		return
	}
	st, err := dl.SetDOMRecording(r.Context(), info.ID, *body.DOM)
	if err != nil {
		h.failErr(w, err)
		return
	}
	h.log.Info("the operator turned a session's DOM recording from the dashboard", "session", info.ID, "on", *body.DOM)
	h.ok(w, st)
}

// sessionDOM returns a page of a session's DOM recording: ?after=SEQ&tab=T.
func (h *Handler) sessionDOM(w http.ResponseWriter, r *http.Request) {
	dl, info, ok := h.domLog(w, r)
	if !ok {
		return
	}
	q := record.DOMQuery{Tab: r.URL.Query().Get("tab"), MaxBytes: 8 << 20}
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", "after must be a batch number", "")
			return
		}
		q.After = n
	}
	if len(q.Tab) > 32 {
		h.fail(w, http.StatusBadRequest, "INVALID_PARAMS", "tab is too long", "")
		return
	}
	pg, err := dl.DOM(info.ID, q)
	if err != nil {
		if c := action.CodeOf(err); c == record.CodeNotActive || c == record.CodeUnavailable {
			h.ok(w, record.DOMPage{Session: info.ID, Batches: nil, Next: q.After})
			return
		}
		h.failErr(w, err)
		return
	}
	h.ok(w, pg)
}

// DOMRecording implements DOMLog: the live state, else what the stored recording says.
func (b serviceBackend) DOMRecording(id string) (runtime.DOMRecording, error) {
	st, err := b.svc.DOMRecordingOf(id)
	if err == nil {
		return st, nil
	}
	if rs := b.svc.Recordings(); rs != nil {
		if s, ok := rs.DOMStatusOf(id); ok {
			return runtime.DOMRecording{Session: s.Session, DOMMeta: s.DOMMeta}, nil
		}
	}
	return runtime.DOMRecording{Session: id, Default: b.svc.RecordConfig().DOM()}, nil
}

// SetDOMRecording implements DOMLog.
func (b serviceBackend) SetDOMRecording(ctx context.Context, id string, on bool) (runtime.DOMRecording, error) {
	return b.svc.SetDOMRecording(ctx, id, on)
}

// DOM implements DOMLog.
func (b serviceBackend) DOM(id string, q record.DOMQuery) (record.DOMPage, error) {
	st := b.svc.Recordings()
	if st == nil {
		return record.DOMPage{}, action.New(record.CodeUnavailable, "recordings are off", "")
	}
	return st.ReadDOM(id, q)
}
