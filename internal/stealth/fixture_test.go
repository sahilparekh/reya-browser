package stealth

import (
	"encoding/json"
	"html"
	"net/http"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/testsite"
)

// The probe fixture: a page that reads what a site would read about the
// browser (navigator, client hints, Intl, screen, request headers), in the
// page itself, in a dedicated worker and in a service worker, and writes the
// results into data attributes on <body>. The tests read those attributes
// from an isolated world; nothing is injected into the page.

const probeHost = "app.test"

// frameHost serves the cross-site frame, which Chrome runs in its own
// process (its own target).
const frameHost = "idp.test"

// probeFrameJS runs inside the cross-site frame.
const probeFrameJS = probeCollect + `
collect().then(function (r) { document.body.dataset.page = JSON.stringify(r); },
  function (e) { document.body.dataset.page = JSON.stringify({ error: String(e) }); });
`

// probeCollect is shared by the page and the workers. It runs as the page's
// (or worker's) own script.
const probeCollect = `
async function collect() {
  var n = self.navigator, d = n.userAgentData;
  var dtf = Intl.DateTimeFormat().resolvedOptions();
  var r = {
    ua: n.userAgent, platform: n.platform, language: n.language, languages: Array.from(n.languages || []),
    tz: dtf.timeZone, locale: dtf.locale, numberLocale: new Intl.NumberFormat().resolvedOptions().locale,
    collatorLocale: new Intl.Collator().resolvedOptions().locale,
    offsetJan: new Date(2026, 0, 15).getTimezoneOffset(), offsetJul: new Date(2026, 6, 15).getTimezoneOffset(),
    dateString: new Date(0).toString(), webdriver: n.webdriver === true, hardwareConcurrency: n.hardwareConcurrency
  };
  if (d) {
    r.brands = d.brands.map(function (b) { return { brand: b.brand, version: b.version }; });
    r.mobile = d.mobile; r.uaPlatform = d.platform;
    var h = await d.getHighEntropyValues(['architecture', 'bitness', 'model', 'platformVersion',
      'fullVersionList', 'wow64', 'formFactors', 'uaFullVersion']);
    r.high = {
      architecture: h.architecture, bitness: h.bitness, model: h.model, platformVersion: h.platformVersion,
      wow64: h.wow64, formFactors: h.formFactors, uaFullVersion: h.uaFullVersion,
      fullVersionList: (h.fullVersionList || []).map(function (b) { return { brand: b.brand, version: b.version }; })
    };
  }
  try {
    var res = await fetch('/stealth/echo', { cache: 'no-store' });
    r.headers = await res.json();
  } catch (e) { r.fetchError = String(e); }
  return r;
}
`

const probeWorkerJS = probeCollect + `
collect().then(function (r) { postMessage(r); }, function (e) { postMessage({ error: String(e) }); });
`

const probeServiceWorkerJS = probeCollect + `
self.addEventListener('install', function () { self.skipWaiting(); });
self.addEventListener('activate', function (e) { e.waitUntil(self.clients.claim()); });
self.addEventListener('message', function (e) {
  var port = e.ports[0];
  collect().then(function (r) { port.postMessage(r); }, function (e) { port.postMessage({ error: String(e) }); });
});
`

const probeSharedWorkerJS = probeCollect + `
self.onconnect = function (e) {
  var port = e.ports[0];
  collect().then(function (r) { port.postMessage(r); }, function (e) { port.postMessage({ error: String(e) }); });
};
`

const probePageJS = "var frameHost = '" + frameHost + "';\n" + probeCollect + `
(async function () {
  var b = document.body.dataset;
  function put(k, v) { b[k] = JSON.stringify(v); }
  try {
    var r = await collect();
    var s = self.screen;
    r.screen = { width: s.width, height: s.height, availWidth: s.availWidth, availHeight: s.availHeight,
      availLeft: s.availLeft, availTop: s.availTop, colorDepth: s.colorDepth, pixelDepth: s.pixelDepth };
    r.window = { innerWidth: innerWidth, innerHeight: innerHeight, outerWidth: outerWidth, outerHeight: outerHeight,
      screenX: screenX, screenY: screenY, dpr: devicePixelRatio };
    put('page', r);
  } catch (e) { put('page', { error: String(e) }); }
  try {
    var w = new Worker('/stealth/worker.js');
    w.onmessage = function (ev) { put('worker', ev.data); };
    w.onerror = function (ev) { put('worker', { error: 'worker failed: ' + ev.message }); };
  } catch (e) { put('worker', { error: String(e) }); }
  if (location.search.indexOf('frame=1') >= 0) {
    var f = document.createElement('iframe');
    f.src = 'https://' + frameHost + '/stealth/frame.html';
    document.body.appendChild(f);
  }
  if (location.search.indexOf('shared=1') >= 0) {
    try {
      var sh = new SharedWorker('/stealth/shared.js');
      sh.port.onmessage = function (ev) { put('shared', ev.data); };
      sh.port.start();
    } catch (e) { put('shared', { error: String(e) }); }
  }
  if (location.search.indexOf('sw=1') >= 0) {
    try {
      await navigator.serviceWorker.register('/stealth/sw.js');
      var reg = await navigator.serviceWorker.ready;
      var ch = new MessageChannel();
      ch.port1.onmessage = function (ev) { put('sw', ev.data); };
      reg.active.postMessage('probe', [ch.port2]);
    } catch (e) { put('sw', { error: String(e) }); }
  }
})();
`

// probeHeaders are the request headers the fixture reports.
var probeHeaders = []string{"User-Agent", "Accept-Language", "Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform"}

func headerMap(r *http.Request) map[string]string {
	m := map[string]string{}
	for _, h := range probeHeaders {
		m[h] = r.Header.Get(h)
	}
	return m
}

// serveProbe registers the fixture's routes on site.
func serveProbe(site *testsite.Site) {
	js := func(src string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/javascript")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(src))
		}
	}
	site.HandleFunc(probeHost, "/stealth/worker.js", js(probeWorkerJS))
	site.HandleFunc(probeHost, "/stealth/sw.js", js(probeServiceWorkerJS))
	site.HandleFunc(probeHost, "/stealth/shared.js", js(probeSharedWorkerJS))
	echo := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(headerMap(r))
	}
	site.HandleFunc(probeHost, "/stealth/echo", echo)
	site.HandleFunc(frameHost, "/stealth/echo", echo)
	page := func(script string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hdr, _ := json.Marshal(headerMap(r))
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			var b strings.Builder
			b.WriteString("<!doctype html><html><head><title>probe</title></head><body data-nav=\"")
			b.WriteString(html.EscapeString(string(hdr)))
			b.WriteString("\"><p>probe</p><script>")
			b.WriteString(script)
			b.WriteString("</script></body></html>")
			_, _ = w.Write([]byte(b.String()))
		}
	}
	site.HandleFunc(probeHost, "/stealth/probe.html", page(probePageJS))
	site.HandleFunc(frameHost, "/stealth/frame.html", page(probeFrameJS))
}
