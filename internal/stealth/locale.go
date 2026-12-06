package stealth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// CanonicalLocale checks a locale and returns it in canonical BCP 47 casing:
// language[-Script][-REGION], for example "de-DE", "zh-Hant-TW", "es-419".
// Underscores are accepted ("de_DE"). Variants, extensions and private-use
// tags are refused: browsers do not report them for a person's language.
func CanonicalLocale(s string) (string, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "_", "-"))
	if s == "" {
		return "", errors.New("empty locale")
	}
	parts := strings.Split(s, "-")
	if len(parts) > 3 {
		return "", fmt.Errorf("locale %q has more than language, script and region", s)
	}
	lang := strings.ToLower(parts[0])
	if !isAlpha(lang) || len(lang) < 2 || len(lang) > 3 {
		return "", fmt.Errorf("locale %q: %q is not a two- or three-letter language code", s, parts[0])
	}
	out := []string{lang}
	rest := parts[1:]
	if len(rest) > 0 && len(rest[0]) == 4 && isAlpha(rest[0]) {
		out = append(out, strings.ToUpper(rest[0][:1])+strings.ToLower(rest[0][1:]))
		rest = rest[1:]
	}
	if len(rest) > 0 {
		r := rest[0]
		switch {
		case len(r) == 2 && isAlpha(r):
			out = append(out, strings.ToUpper(r))
		case len(r) == 3 && isDigits(r):
			out = append(out, r)
		default:
			return "", fmt.Errorf("locale %q: %q is not a region (two letters or three digits)", s, r)
		}
		rest = rest[1:]
	}
	if len(rest) > 0 {
		return "", fmt.Errorf("locale %q: unexpected %q", s, rest[0])
	}
	return strings.Join(out, "-"), nil
}

// BrowserLocale checks a locale and returns the form a browser reports for
// it. Chrome's language list has no script subtags except Serbian Latin, so
// Chinese scripts map to the regional forms Chrome uses (zh-Hant-TW ->
// zh-TW, zh-Hant -> zh-TW, zh-Hans -> zh-CN), Serbian Cyrillic drops its
// script and Serbian Latin becomes "sr-Latn". Other scripts, "und", numeric
// regions other than Latin America (419) and private-use regions are
// refused: no browser reports them.
func BrowserLocale(s string) (string, error) {
	c, err := CanonicalLocale(s)
	if err != nil {
		return "", err
	}
	lang, script, region := localeParts(c)
	switch lang {
	case "und", "mul", "zxx", "mis":
		return "", fmt.Errorf("locale %q has no language", s)
	}
	if lang >= "qaa" && lang <= "qtz" {
		return "", fmt.Errorf("locale %q: %q is a private-use language", s, lang)
	}
	switch {
	case region == "":
	case isDigits(region):
		if region != "419" {
			return "", fmt.Errorf("locale %q: region %q is not used by browsers (only 419, Latin America)", s, region)
		}
	case region == "AA" || region == "ZZ" || (region >= "QM" && region <= "QZ") || (region >= "XA" && region <= "XZ"):
		return "", fmt.Errorf("locale %q: %q is a private-use region", s, region)
	}
	switch {
	case script == "":
		return c, nil
	case lang == "zh" && script == "Hant":
		switch region {
		case "":
			return "zh-TW", nil
		case "TW", "HK", "MO":
			return "zh-" + region, nil
		}
	case lang == "zh" && script == "Hans":
		switch region {
		case "":
			return "zh-CN", nil
		case "CN", "SG", "MY":
			return "zh-" + region, nil
		}
	case lang == "sr" && script == "Latn":
		return "sr-Latn", nil
	case lang == "sr" && script == "Cyrl":
		if region == "" {
			return "sr", nil
		}
		return "sr-" + region, nil
	}
	return "", fmt.Errorf("locale %q: browsers do not report the %s script for this language and region; give the locale without it", s, script)
}

func isAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return s != ""
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// localeParts splits a canonical locale into language, script and region.
func localeParts(locale string) (lang, script, region string) {
	parts := strings.Split(locale, "-")
	lang = parts[0]
	for _, p := range parts[1:] {
		if len(p) == 4 {
			script = p
		} else {
			region = p
		}
	}
	return lang, script, region
}

// AcceptLanguage returns the language list a person with this locale
// typically has: the locale, its bare language, then English as a second
// language, which most real users keep ("de-DE,de,en-US,en"). An English
// locale gives "en-GB,en-US,en", the order Chrome itself uses. The form has no
// q-values: Chrome adds them to the header. An invalid locale gives "".
func AcceptLanguage(locale string) string {
	locale, err := BrowserLocale(locale)
	if err != nil {
		return ""
	}
	lang, _, _ := localeParts(locale)
	list := []string{locale}
	if lang != "en" {
		list = append(list, lang)
	}
	list = append(list, "en-US", "en")
	return strings.Join(dedupe(list), ",")
}

func dedupe(list []string) []string {
	seen := map[string]bool{}
	out := list[:0:0]
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// checkAcceptLanguage validates a stored Accept-Language list (pref form:
// comma-separated locales without q-values) and requires it to start with
// locale.
func checkAcceptLanguage(list, locale string) error {
	if list == "" {
		if locale != "" {
			return errors.New("accept_language is empty while locale is set")
		}
		return nil
	}
	items := strings.Split(list, ",")
	for i, it := range items {
		c, err := BrowserLocale(it)
		if err != nil {
			return fmt.Errorf("accept_language: %w", err)
		}
		if c != it {
			return fmt.Errorf("accept_language: %q is not in browser form %q", it, c)
		}
		if i == 0 && locale != "" && c != locale {
			return fmt.Errorf("accept_language starts with %q, not the persona locale %q", c, locale)
		}
	}
	if locale == "" {
		return errors.New("accept_language is set while locale is empty")
	}
	return nil
}

// posixLocale returns the environment form of a browser-form locale
// ("de-DE" -> "de_DE.UTF-8"), as read from LANG on Linux. Serbian Latin uses
// the glibc modifier ("sr_RS.UTF-8@latin").
func posixLocale(locale string) string {
	lang, script, region := localeParts(locale)
	if lang == "sr" && script == "Latn" {
		return "sr_RS.UTF-8@latin"
	}
	if region != "" {
		return lang + "_" + region + ".UTF-8"
	}
	return lang + ".UTF-8"
}

// languageEnv returns the LANGUAGE form ("de_DE:de"), the list Chrome on
// Linux picks its interface language from.
func languageEnv(locale string) string {
	lang, script, region := localeParts(locale)
	if lang == "sr" && script == "Latn" {
		return "sr@latin"
	}
	if region != "" {
		return lang + "_" + region + ":" + lang
	}
	return lang
}

// chromeUILocales are the locales Chrome ships its interface in. Chrome picks
// one of them as the application locale, and its renderers use that as the
// default locale of Intl: a browser on a German system reports "de" there,
// not "de-DE".
var chromeUILocales = map[string]bool{}

func init() {
	for _, l := range strings.Fields(`af am ar as az be bg bn bs ca cs cy da de el en-GB en-US es es-419 et eu
		fa fi fil fr fr-CA gl gu he hi hr hu hy id is it ja ka kk km kn ko ky lo lt lv mk ml mn mr ms my nb ne
		nl or pa pl pt-BR pt-PT ro ru si sk sl sq sr sr-Latn sv sw ta te th tr uk ur uz vi zh-CN zh-HK zh-TW zu`) {
		chromeUILocales[l] = true
	}
}

// ChromeUILocale returns the interface locale Chrome resolves for a person's
// locale, following the fallbacks Chrome applies (an English locale outside
// the US uses British English, Spanish outside Spain uses Latin-American
// Spanish, Portuguese outside Brazil European Portuguese, Chinese by region
// and script, and a few legacy language codes). Unsupported languages fall
// back to "en-US", as Chrome does. Intl's default locale in pages and workers
// is this value, so it is also what a locale override should set to look like
// a browser launched in that language.
func ChromeUILocale(locale string) string {
	locale, err := CanonicalLocale(locale)
	if err != nil {
		return "en-US"
	}
	if chromeUILocales[locale] {
		return locale
	}
	lang, script, region := localeParts(locale)
	switch lang {
	case "en":
		switch region {
		case "", "US", "PR", "UM", "VI", "AS", "GU", "MP":
			return "en-US"
		}
		return "en-GB"
	case "es":
		if region == "ES" || region == "" {
			return "es"
		}
		return "es-419"
	case "pt":
		if region == "BR" || region == "" {
			return "pt-BR"
		}
		return "pt-PT"
	case "zh":
		switch {
		case region == "HK" || region == "MO":
			return "zh-HK"
		case region == "TW" || script == "Hant":
			return "zh-TW"
		}
		return "zh-CN"
	case "sr":
		if script == "Latn" {
			return "sr-Latn"
		}
		return "sr"
	case "no", "nn":
		return "nb"
	case "iw":
		return "he"
	case "tl":
		return "fil"
	case "in":
		return "id"
	}
	if chromeUILocales[lang] {
		return lang
	}
	return "en-US"
}

// icuLocale returns the ICU form of a locale ("de-DE" -> "de_DE"), as the
// protocol's locale override expects.
func icuLocale(locale string) string { return strings.ReplaceAll(locale, "-", "_") }

var tzName = regexp.MustCompile(`^[A-Za-z][A-Za-z_+\-]*(/[A-Za-z][A-Za-z_+\-]*){0,2}$`)

// notZones are files in the time zone database that are not zones a person
// can be in. ICU, which Chrome uses, does not know them as zones and reports
// no time zone name at all.
var notZones = map[string]bool{"Factory": true, "posixrules": true, "localtime": true, "leapseconds": true, "SECURITY": true}

// notZoneDirs hold alternative copies of the database, not zone names.
var notZoneDirs = []string{"posix/", "right/", "SystemV/"}

// zoneinfoDirs are where Go looks for the system time zone database.
func zoneinfoDirs() []string {
	dirs := []string{}
	if z := os.Getenv("ZONEINFO"); z != "" {
		dirs = append(dirs, z)
	}
	return append(dirs, "/usr/share/zoneinfo/", "/usr/share/lib/zoneinfo/", "/usr/lib/locale/TZ/", "/etc/zoneinfo/")
}

type zoneDB struct {
	root  string          // the system database directory, or ""
	names map[string]bool // zones and links from tzdata.zi, or nil
}

var (
	zoneOnce sync.Once
	zones    zoneDB
)

// systemZones finds the host's time zone database and, when it ships the
// compiled zone list (tzdata.zi, present on current macOS and Linux), the
// exact names of every zone and link in it.
func systemZones() zoneDB {
	zoneOnce.Do(func() {
		for _, d := range zoneinfoDirs() {
			if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
				continue
			}
			zones.root = d
			raw, err := os.ReadFile(filepath.Join(d, "tzdata.zi"))
			if err != nil {
				return
			}
			zones.names = map[string]bool{}
			for _, line := range strings.Split(string(raw), "\n") {
				f := strings.Fields(line)
				switch {
				case len(f) >= 2 && f[0] == "Z":
					zones.names[f[1]] = true
				case len(f) >= 3 && f[0] == "L":
					zones.names[f[2]] = true
				}
			}
			return
		}
	})
	return zones
}

// exactCase reports whether every part of name exists under root spelled
// exactly so; a case-insensitive file system would otherwise accept
// "europe/berlin".
func exactCase(root, name string) bool {
	dir := root
	for _, part := range strings.Split(name, "/") {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		found := false
		for _, e := range entries {
			if e.Name() == part {
				found = true
				break
			}
		}
		if !found {
			return false
		}
		dir = filepath.Join(dir, part)
	}
	return true
}

// CheckTimezone validates an IANA time zone name such as "Europe/Berlin". It
// must be spelled exactly as in the time zone database (Chrome's ICU knows no
// other spelling and would report no zone), and be a zone, not a database
// file such as "posixrules". Names with digits ("Etc/GMT-9", "EST5EDT") are
// refused: ICU on Linux ignores a TZ value that contains digits and falls
// back to the host's zone, so such a persona would not travel between hosts.
// Without a time zone database on the host only the form is checked.
func CheckTimezone(name string) error {
	if name == "" {
		return errors.New("empty time zone")
	}
	if name == "Local" || !tzName.MatchString(name) || strings.Contains(name, "..") {
		if strings.ContainsAny(name, "0123456789") && tzName.MatchString(strings.Map(dropDigits, name)) {
			return fmt.Errorf("%q: zone names with digits are not used; pick the city zone (for example Asia/Tokyo instead of Etc/GMT-9)", name)
		}
		return fmt.Errorf("%q is not an IANA time zone name (for example Europe/Berlin)", name)
	}
	if notZones[name] {
		return fmt.Errorf("%q is a time zone database file, not a zone", name)
	}
	for _, d := range notZoneDirs {
		if strings.HasPrefix(name, d) {
			return fmt.Errorf("%q is not a zone name; drop the %q prefix", name, d)
		}
	}
	db := systemZones()
	switch {
	case db.names != nil:
		if !db.names[name] {
			return fmt.Errorf("%q is not a known time zone (names are case-sensitive)", name)
		}
	case db.root != "":
		if !exactCase(db.root, name) {
			return fmt.Errorf("%q is not a known time zone (names are case-sensitive)", name)
		}
	}
	if db.root != "" || goTZData() {
		// Go's own database (a zip file, or one embedded in the binary) matches names exactly,
		// so it also refuses "europe/berlin" where no system database exists (Windows).
		if _, err := time.LoadLocation(name); err != nil {
			return fmt.Errorf("%q is not a known time zone (names are case-sensitive)", name)
		}
	}
	return nil
}

// goTZData reports whether Go's time zone database can be read (without a system one, as on
// Windows): when it cannot, names are only checked for their form.
var goTZData = sync.OnceValue(func() bool {
	_, err := time.LoadLocation("Europe/Berlin")
	return err == nil
})

func dropDigits(r rune) rune {
	if r >= '0' && r <= '9' {
		return 'x'
	}
	return r
}
