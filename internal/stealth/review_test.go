package stealth

import (
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Checks of behaviour found risky in review.

// On a case-insensitive file system (the macOS default) Go's time zone
// lookup opens "europe/berlin" as the Europe/Berlin file, so CheckTimezone
// accepts names in the wrong case. ICU (Chrome) and the protocol's time zone
// override only know the canonical spelling, so the persona's TZ is not what
// pages see. Names that are tzdata files but not zones ("posixrules",
// "Factory") get through the same way.
func TestReviewTimezoneCaseAndNonZones(t *testing.T) {
	for _, z := range []string{"europe/berlin", "ASIA/TOKYO", "posixrules", "Factory"} {
		if err := CheckTimezone(z); err == nil {
			t.Errorf("CheckTimezone(%q) accepted a name Chrome does not know as a zone", z)
		}
	}
	if _, err := Derive(Host{OS: OSMacOS, Arch: "arm64"}, DeriveOptions{Seed: 7, Geo: &Geo{Timezone: "asia/tokyo"}}); err == nil {
		t.Errorf("Derive stored a non-canonical time zone name")
	}
}

// encoding/json matches struct fields case-insensitively, so a key that
// differs from a known one only in case ("Timezone") would be decoded into
// the field and also kept as an unknown field, written back after the real
// one and winning again on the next load: any change to that field would
// silently revert. Such a file is refused instead; truly unknown keys are
// still kept.
func TestReviewCaseVariantKeyRefused(t *testing.T) {
	dir := t.TempDir()
	p, err := Derive(Host{OS: OSLinux, Arch: "amd64"}, DeriveOptions{Seed: 9, Now: time.Unix(1e9, 0), Geo: &Geo{Timezone: "Asia/Tokyo"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := SavePersona(dir, p); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(PersonaPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"Timezone"`, `"TIMEZONE"`, `"timeZone"`} {
		edited := strings.Replace(string(raw), `"timezone"`, key, 1)
		if edited == string(raw) {
			t.Fatalf("fixture: no timezone key in %s", raw)
		}
		if err := os.WriteFile(PersonaPath(dir), []byte(edited), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadPersona(dir); action.CodeOf(err) != CodePersonaInvalid {
			t.Errorf("%s: %v", key, err)
		}
		if got, _ := os.ReadFile(PersonaPath(dir)); string(got) != edited {
			t.Errorf("%s: a refused file was changed", key)
		}
	}
	// An unknown key survives Relocate, Save and Load.
	edited := strings.Replace(string(raw), `"timezone"`, `"future_field": 1, "timezone"`, 1)
	if err := os.WriteFile(PersonaPath(dir), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	q, err := LoadPersona(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Relocate(Geo{Timezone: "Europe/Paris"}, time.Unix(2e9, 0)); err != nil {
		t.Fatal(err)
	}
	if err := SavePersona(dir, q); err != nil {
		t.Fatal(err)
	}
	r, err := LoadPersona(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.Timezone != "Europe/Paris" {
		t.Errorf("after Relocate+Save+Load the time zone is %q, want Europe/Paris", r.Timezone)
	}
	if got, _ := os.ReadFile(PersonaPath(dir)); !strings.Contains(string(got), `"future_field": 1`) {
		t.Errorf("unknown key dropped: %s", got)
	}
}

// Edge's product version is not its Chromium version (Edge 120.0.2210.91 is
// built on Chromium 120.0.6099.x), and real Edge reports both in
// fullVersionList. Without the Chromium version the pair cannot be built.
func TestReviewEdgeChromiumFullVersion(t *testing.T) {
	host := Host{OS: OSMacOS, Arch: "arm64", OSVersion: "15.5.0"}
	if _, err := BuildUserAgent(host, BrowserInfo{Version: "120.0.2210.91", Brand: BrandEdge}); action.CodeOf(err) != CodeBrowserInfoInvalid {
		t.Errorf("Edge without its Chromium version: %v", err)
	}
	ua, err := BuildUserAgent(host, BrowserInfo{Version: "120.0.2210.91", ChromiumVersion: "120.0.6099.217", Brand: BrandEdge})
	if err != nil {
		t.Fatal(err)
	}
	var chromium, edge string
	for _, b := range ua.Metadata.FullVersionList {
		switch b.Brand {
		case "Chromium":
			chromium = b.Version
		case BrandEdge:
			edge = b.Version
		}
	}
	if chromium != "120.0.6099.217" || edge != "120.0.2210.91" {
		t.Errorf("fullVersionList: Chromium %q, Microsoft Edge %q", chromium, edge)
	}
}

// DetectHost takes the architecture from the Go binary. An amd64 build run
// under Rosetta on Apple silicon reports x86, while Chrome on that Mac
// (native or translated) reports "arm" in client hints, and its WebGL
// renderer names an Apple GPU. Run with GOARCH=amd64 on an arm64 Mac.
func TestReviewTranslatedArch(t *testing.T) {
	out, err := exec.Command("sysctl", "-n", "sysctl.proc_translated").Output()
	if err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Skip("not running translated (run with GOARCH=amd64 on Apple silicon)")
	}
	ua, err := BuildUserAgent(DetectHost(), BrowserInfo{Version: "140.0.7339.81", Brand: BrandChrome})
	if err != nil {
		t.Fatal(err)
	}
	if ua.Metadata.Architecture != "arm" {
		t.Errorf("translated process on Apple silicon: architecture %q, Chrome reports \"arm\"", ua.Metadata.Architecture)
	}
}

// Any Unix that is not macOS is treated as Linux, so on FreeBSD or OpenBSD
// the user agent and client hints would claim Linux.
func TestReviewOtherUnixClaimsLinux(t *testing.T) {
	for _, goos := range []string{"freebsd", "openbsd", "netbsd"} {
		if got := hostOS(goos); got == OSLinux {
			t.Errorf("hostOS(%q) = %q: the browser would claim Linux", goos, got)
		}
	}
}

// Passing checks of behaviour that looked risky.

func TestReviewGreaseKnownVersions(t *testing.T) {
	// Values observed in real headful Chrome.
	for _, c := range []struct {
		major int
		want  string
	}{
		{120, `"Not_A Brand";v="8", "Chromium";v="120", "Google Chrome";v="120"`},
		{131, `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`},
	} {
		got := SecCHUA(BrandList(c.major, BrandChrome, itoa(c.major), false))
		if got != c.want {
			t.Errorf("major %d: %s, want %s", c.major, got, c.want)
		}
	}
}

func itoa(n int) string {
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestReviewReducedUAFrozenOnEveryArch(t *testing.T) {
	for _, h := range []Host{{OSMacOS, "arm64", "26.1.0"}, {OSMacOS, "amd64", "13.6.0"}, {OSLinux, "arm64", "6.8.0"}, {OSLinux, "amd64", "6.8.0"}} {
		ua, err := BuildUserAgent(h, BrowserInfo{Version: "140.0.7339.81", Brand: BrandChrome})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{OSMacOS: "(Macintosh; Intel Mac OS X 10_15_7)", OSLinux: "(X11; Linux x86_64)"}[h.OS]
		if !strings.Contains(ua.String, want) || !strings.HasSuffix(ua.String, "Chrome/140.0.0.0 Safari/537.36") {
			t.Errorf("%+v: %s", h, ua.String)
		}
		wantArch := map[string]string{"arm64": "arm", "amd64": "x86"}[h.Arch]
		// Linux reports an empty platform version, as a real Chrome there does.
		wantVersion := map[string]string{OSMacOS: h.OSVersion, OSLinux: ""}[h.OS]
		if ua.Metadata.Architecture != wantArch || ua.Metadata.Bitness != "64" || ua.Metadata.PlatformVersion != wantVersion {
			t.Errorf("%+v: %+v", h, ua.Metadata)
		}
	}
}

func TestReviewLaunchArgsAreSingleWords(t *testing.T) {
	for _, loc := range []string{"de-DE", "zh-Hant-TW", "es-419", "sr-Latn-RS"} {
		for _, h := range []Host{{OS: OSLinux, Arch: "amd64"}, {OS: OSMacOS, Arch: "arm64"}} {
			p, err := Derive(h, DeriveOptions{Seed: 3, Geo: &Geo{Timezone: "Asia/Karachi", Locale: loc}})
			if err != nil {
				t.Fatal(err)
			}
			for _, headless := range []bool{false, true} {
				id, err := NewIdentity(p, Runtime{Host: h, Browser: BrowserInfo{Version: "140.0.7339.81", Brand: BrandChrome}, Headless: headless})
				if err != nil {
					t.Fatal(err)
				}
				l := id.Launch()
				for _, a := range append(append([]string{}, l.Args...), l.Env...) {
					if strings.ContainsAny(a, "\n\r\x00") {
						t.Errorf("%q", a)
					}
				}
			}
		}
	}
}

func TestReviewPrefsKeepsNumbersAndRefusesScalarParent(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/Default", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/Default/Preferences", []byte(`{"a":12345678901234567890,"intl":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePrefs(dir, map[string]any{"intl.accept_languages": "de-DE,de"}); err == nil {
		t.Error("a scalar intl was replaced")
	}
	raw, _ := os.ReadFile(dir + "/Default/Preferences")
	if string(raw) != `{"a":12345678901234567890,"intl":"x"}` {
		t.Errorf("file changed after a refused merge: %s", raw)
	}
}

// Real Chrome: the persona's time zone (in TZ, or per page on Windows, whose
// Chrome ignores TZ) must be the one pages see. A name in the wrong case gets the offset right but Intl reports no
// time zone name at all, and ICU on Linux ignores a TZ name with digits, so
// both are refused; a canonical name, including a three-part one, is what
// pages report.
func TestReviewChromeTimezoneSpellings(t *testing.T) {
	for _, z := range []string{"asia/tokyo", "Etc/GMT-9"} {
		if CheckTimezone(z) == nil {
			t.Errorf("CheckTimezone(%q) accepted", z)
		}
	}
	// Intl reports ICU's own canonical id, as an unmodified browser in that
	// zone does.
	cases := []struct {
		tz, want string
		offset   int
	}{{"Asia/Tokyo", "Asia/Tokyo", -540}, {"America/Argentina/Buenos_Aires", "America/Buenos_Aires", 180}}
	for _, c := range cases {
		t.Run(c.tz, func(t *testing.T) {
			bi := testBrowser(t)
			p, err := Derive(DetectHost(), DeriveOptions{Seed: 11, ChromeMajor: bi.Major(), Geo: &Geo{Timezone: c.tz, Locale: "de-DE"}})
			if err != nil {
				t.Fatal(err)
			}
			env, _ := startWithIdentity(t, p)
			s := env.open(t, "https://"+probeHost+"/stealth/probe.html")
			views, _ := env.readProbe(t, s, "page")
			v := views["page"]
			if v.OffsetJan != c.offset || v.TZ != c.want {
				t.Errorf("zone %s: page sees time zone %q (offset %d), want %s (%d)", c.tz, v.TZ, v.OffsetJan, c.want, c.offset)
			}
		})
	}
}

// Real Chrome: the request for a service worker's main script is made before
// the worker's target exists, so no per-target override reaches it. Its
// headers must still carry no headless marker.
func TestReviewChromeServiceWorkerScriptHeaders(t *testing.T) {
	bi := testBrowser(t)
	p := testPersona(t, bi)
	env, id := startWithIdentity(t, p)
	got := make(chan map[string]string, 4)
	env.site.HandleFunc(probeHost, "/review/sw.js", func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- headerMap(r):
		default:
		}
		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("self.addEventListener('fetch', function () {});"))
	})
	env.site.HandleFunc(probeHost, "/review/sw.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><body><script>navigator.serviceWorker.register('/review/sw.js');</script></body>"))
	})
	env.open(t, "https://"+probeHost+"/review/sw.html")
	ua, _ := id.UserAgent()
	select {
	case h := <-got:
		for k, v := range h {
			if !HeadlessFree(v) {
				t.Errorf("service worker script request header %s: %q", k, v)
			}
		}
		if h["User-Agent"] != ua.String {
			t.Errorf("service worker script User-Agent %q, want %q", h["User-Agent"], ua.String)
		}
		if h["Sec-Ch-Ua"] != "" && h["Sec-Ch-Ua"] != SecCHUA(ua.Metadata.Brands) {
			t.Errorf("service worker script Sec-CH-UA %q, want %q", h["Sec-Ch-Ua"], SecCHUA(ua.Metadata.Brands))
		}
		t.Logf("service worker script headers: %v", h)
	case <-ctxT(t).Done():
		t.Fatal("the service worker script was never requested")
	}
}
