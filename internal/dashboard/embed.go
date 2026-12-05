package dashboard

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

// web holds the dashboard's static files: one page, one script, one style sheet.
//
//go:embed web
var web embed.FS

// asset is one embedded file with its content hash for ETag.
type asset struct {
	body  []byte
	ctype string
	etag  string
}

var assets = loadAssets()

func loadAssets() map[string]asset {
	out := map[string]asset{}
	_ = fs.WalkDir(web, "web", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := web.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		ct := mime.TypeByExtension(path.Ext(p))
		switch path.Ext(p) {
		case ".js":
			ct = "text/javascript; charset=utf-8"
		case ".css":
			ct = "text/css; charset=utf-8"
		case ".html":
			ct = "text/html; charset=utf-8"
		case ".svg":
			ct = "image/svg+xml"
		}
		out[strings.TrimPrefix(p, "web/")] = asset{body: b, ctype: ct, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
		return nil
	})
	return out
}

// AssetsSize returns the total size of the embedded files, in bytes.
func AssetsSize() (n int) {
	for _, a := range assets {
		n += len(a.body)
	}
	return n
}

func (h *Handler) serveAsset(w http.ResponseWriter, r *http.Request, name string) {
	a, ok := assets[name]
	if !ok {
		h.fail(w, http.StatusNotFound, "ROUTE_NOT_FOUND", "no such file", "")
		return
	}
	w.Header().Set("Content-Type", a.ctype)
	w.Header().Set("ETag", a.etag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == a.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(a.body)
}

func (h *Handler) page(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h.serveAsset(w, r, name) }
}

func (h *Handler) asset(w http.ResponseWriter, r *http.Request) {
	f := r.PathValue("file")
	if strings.ContainsAny(f, "/\\") || f == "index.html" {
		h.fail(w, http.StatusNotFound, "ROUTE_NOT_FOUND", "no such file", "")
		return
	}
	if f == "rrweb-replay.js" {
		h.replayScript(w, r)
		return
	}
	h.serveAsset(w, r, "assets/"+f)
}

// signedOutPage is the small page shown instead of the dashboard when a sign-in link fails.
func (h *Handler) signedOutPage(w http.ResponseWriter, status int, why string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Reya Browser</title>` +
		`<link rel="stylesheet" href="` + Prefix + `/assets/app.css"></head><body><main class="signed-out"><h1>Reya Browser</h1><p>` +
		html.EscapeString(why) + `</p><p>Run <code>reya-browser dashboard</code> on this machine for a new link.</p></main></body></html>`))
}
