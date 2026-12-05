package detect

import (
	"bytes"
	"embed"
	"encoding/json"
	"html"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// The probe pages. They are plain files so they can be read and reviewed
// as what a site would serve; nothing in them is generated.
//
//go:embed testdata/probe
var probeFiles embed.FS

// probeHeaders are the request headers the fixture echoes back.
var probeHeaders = []string{"User-Agent", "Accept-Language", "Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform",
	"Sec-Ch-Ua-Platform-Version", "Sec-Ch-Ua-Model"}

// acceptCH asks for the high-entropy hints the platform-version check reads
// from requests; the browser sends them on the origin's later requests.
const acceptCH = "Sec-CH-UA-Platform-Version, Sec-CH-UA-Model"

// pageCSP forbids eval and inline script on every probe page, so a browser
// whose policy is bypassed shows it.
const pageCSP = "script-src 'self'; worker-src 'self'; object-src 'none'"

// newSite starts the fixture server with the probe pages on both hosts.
func newSite() (*fixtureServer, error) {
	sub, err := subProbeFiles()
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/probe/", probeHandler(sub))
	return newFixtureServer([]string{ProbeHost, OtherHost}, mux)
}

// subProbeFiles is the probe directory as a file system.
func subProbeFiles() (fs.FS, error) { return fs.Sub(probeFiles, "testdata/probe") }

func headerMap(r *http.Request) map[string]string {
	m := map[string]string{}
	for _, k := range probeHeaders {
		m[k] = r.Header.Get(k)
	}
	return m
}

// probeHandler serves the probe files under /probe/, an echo of the request
// headers at /probe/echo, and fills the {{NAV}} placeholder of a page with
// the headers of its own request.
func probeHandler(files fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/probe/")
		if name == "echo" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(headerMap(r))
			return
		}
		if name == "" || name == "/probe" {
			name = "index.html"
		}
		body, err := fs.ReadFile(files, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		switch path.Ext(name) {
		case ".html":
			nav, _ := json.Marshal(headerMap(r))
			body = bytes.ReplaceAll(body, []byte("{{NAV}}"), []byte(html.EscapeString(string(nav))))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", pageCSP)
			w.Header().Set("Accept-CH", acceptCH)
		case ".js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		case ".css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		}
		_, _ = w.Write(body)
	})
}
