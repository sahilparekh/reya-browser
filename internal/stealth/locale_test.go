package stealth

import (
	"strings"
	"testing"
)

func TestCanonicalLocale(t *testing.T) {
	ok := map[string]string{
		"de-DE": "de-DE", "de_de": "de-DE", "DE-de": "de-DE", "en": "en", "es-419": "es-419",
		"zh-hant-tw": "zh-Hant-TW", "sr-Latn": "sr-Latn", " fil-PH ": "fil-PH",
	}
	for in, want := range ok {
		got, err := CanonicalLocale(in)
		if err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "d", "deutsch", "de-DEU", "de-DE-x-priv", "de-DE-1996", "12-DE", "de--DE", "de-D3", "en-US-u-ca-buddhist"} {
		if got, err := CanonicalLocale(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestAcceptLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"de-DE":      "de-DE,de,en-US,en",
		"de_ch":      "de-CH,de,en-US,en",
		"en-US":      "en-US,en",
		"en-GB":      "en-GB,en-US,en",
		"en":         "en,en-US",
		"ja-JP":      "ja-JP,ja,en-US,en",
		"fr":         "fr,en-US,en",
		"zh-Hant-TW": "zh-TW,zh,en-US,en",
		"sr-Latn-RS": "sr-Latn,sr,en-US,en",
		"und":        "",
		"bogus-":     "",
	} {
		if got := AcceptLanguage(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
		if want != "" {
			l, _ := BrowserLocale(in)
			if err := checkAcceptLanguage(AcceptLanguage(in), l); err != nil {
				t.Errorf("%q: own list rejected: %v", in, err)
			}
		}
	}
}

func TestCheckAcceptLanguage(t *testing.T) {
	bad := []struct{ list, locale string }{
		{"de-DE,de", "fr-FR"},       // does not start with the locale
		{"de-DE,de;q=0.9", "de-DE"}, // q-values are the header form
		{"de-de,de", "de-de"},       // not canonical
		{"", "de-DE"},
		{"de-DE", ""},
		{"de-DE,,de", "de-DE"},
	}
	for _, b := range bad {
		if err := checkAcceptLanguage(b.list, b.locale); err == nil {
			t.Errorf("%+v accepted", b)
		}
	}
	if err := checkAcceptLanguage("", ""); err != nil {
		t.Error(err)
	}
}

// What Chrome resolves as its interface locale, which Intl in pages then
// reports (a German Mac reports "de", seen on Chrome 158).
func TestChromeUILocale(t *testing.T) {
	for in, want := range map[string]string{
		"de-DE": "de", "de-CH": "de", "de": "de", "en-US": "en-US", "en": "en-US", "en-GB": "en-GB", "en-IN": "en-GB",
		"en-AU": "en-GB", "es-ES": "es", "es-MX": "es-419", "es-419": "es-419", "pt-BR": "pt-BR", "pt-PT": "pt-PT",
		"pt-AO": "pt-PT", "pt": "pt-BR", "zh-CN": "zh-CN", "zh-TW": "zh-TW", "zh-HK": "zh-HK", "zh-Hant": "zh-TW",
		"zh-SG": "zh-CN", "fr-CA": "fr-CA", "fr-BE": "fr", "ja-JP": "ja", "nn-NO": "nb", "no": "nb", "iw": "he",
		"tl": "fil", "sr-Latn-RS": "sr-Latn", "sr-RS": "sr", "xx-YY": "en-US", "": "en-US",
	} {
		if got := ChromeUILocale(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestEnvLocaleForms(t *testing.T) {
	for in, want := range map[string][2]string{
		"de-DE":   {"de_DE.UTF-8", "de_DE:de"},
		"de":      {"de.UTF-8", "de"},
		"ja":      {"ja.UTF-8", "ja"},
		"es-419":  {"es_419.UTF-8", "es_419:es"},
		"zh-TW":   {"zh_TW.UTF-8", "zh_TW:zh"},
		"sr-Latn": {"sr_RS.UTF-8@latin", "sr@latin"},
	} {
		if got := [2]string{posixLocale(in), languageEnv(in)}; got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	if icuLocale("sr-Latn") != "sr_Latn" {
		t.Error("icuLocale")
	}
}

func TestBrowserLocale(t *testing.T) {
	for in, want := range map[string]string{
		"de_de": "de-DE", "es-419": "es-419", "zh-Hant-TW": "zh-TW", "zh-hant": "zh-TW", "zh-Hant-HK": "zh-HK",
		"zh-Hans": "zh-CN", "zh-Hans-SG": "zh-SG", "zh-CN": "zh-CN", "sr-Latn-RS": "sr-Latn", "sr-Latn": "sr-Latn",
		"sr-Cyrl-RS": "sr-RS", "sr-Cyrl": "sr", "fil-PH": "fil-PH",
	} {
		got, err := BrowserLocale(in)
		if err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"und", "und-DE", "qaa", "de-150", "de-001", "en-ZZ", "en-XA", "en-QO", "en-AA",
		"uz-Cyrl-UZ", "zh-Hant-CN", "en-Latn-US", "pa-Arab"} {
		if got, err := BrowserLocale(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestCheckTimezone(t *testing.T) {
	for _, tz := range []string{"Europe/Berlin", "Asia/Tokyo", "America/Argentina/Buenos_Aires", "UTC", "Etc/UTC", "Asia/Calcutta"} {
		if err := CheckTimezone(tz); err != nil {
			t.Errorf("%s: %v", tz, err)
		}
	}
	bad := []string{"", "Local", "../etc/passwd", "Europe/../../x", "/etc/localtime", "Europe Berlin", "Europe/Berlin\n",
		"Etc/GMT+5", "Etc/GMT-9", "EST5EDT", "posixrules", "Factory", "localtime", "posix/Europe/Berlin", "right/UTC"}
	if systemZones().root != "" {
		bad = append(bad, "Mars/Olympus_Mons", "Europe/Berln", "europe/berlin", "ASIA/TOKYO", "Asia/tokyo")
	}
	for _, tz := range bad {
		if err := CheckTimezone(tz); err == nil {
			t.Errorf("%q accepted", tz)
		}
	}
}

func TestExactCase(t *testing.T) {
	root := systemZones().root
	if root == "" {
		t.Skip("no time zone database")
	}
	if !exactCase(root, "Europe/Berlin") || exactCase(root, "europe/Berlin") || exactCase(root, "Europe/BERLIN") {
		t.Error("exactCase")
	}
}

func TestNormalizeVersion3(t *testing.T) {
	for in, want := range map[string]string{
		"26.6.2": "26.6.2", "15.5": "15.5.0", "14": "14.0.0", "6.8.0-45-generic": "6.8.0", "5.15.153.1-microsoft-standard-WSL2": "5.15.153",
		"": "", "abc": "", "6.08.1": "6.8.1", " 13.0.1 \n": "13.0.1",
	} {
		if got := normalizeVersion3(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestDetectHost(t *testing.T) {
	h := DetectHost()
	if h.OS == "" || h.Arch == "" {
		t.Fatalf("%+v", h)
	}
	if (h.OS == OSMacOS || h.OS == OSLinux) && strings.Count(h.OSVersion, ".") != 2 {
		t.Errorf("os version %q", h.OSVersion)
	}
}
