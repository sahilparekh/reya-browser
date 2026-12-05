package geo

import (
	"strings"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/stealth"
)

func TestCountryTableInvariants(t *testing.T) {
	rows := Countries()
	if len(rows) < 240 {
		t.Fatalf("only %d countries", len(rows))
	}
	prev := ""
	for _, c := range rows {
		if len(c.Code) != 2 || strings.ToUpper(c.Code) != c.Code || c.Code[0] < 'A' || c.Code[1] < 'A' || c.Code[0] > 'Z' || c.Code[1] > 'Z' {
			t.Errorf("%q: code is not two upper-case letters", c.Code)
		}
		if c.Code <= prev {
			t.Errorf("%s: table not sorted or duplicated after %s", c.Code, prev)
		}
		prev = c.Code
		if err := stealth.CheckTimezone(c.Timezone); err != nil {
			t.Errorf("%s: time zone %q: %v", c.Code, c.Timezone, err)
		}
		l, err := stealth.BrowserLocale(c.Locale)
		if err != nil || l != c.Locale {
			t.Errorf("%s: locale %q is not in browser form (%q, %v)", c.Code, c.Locale, l, err)
		}
		g, err := stealth.Geo{Country: c.Code, Timezone: c.Timezone, Locale: c.Locale, AccuracyM: CountryAccuracyM, Source: ProviderName + ":2026-12"}.Normalize()
		if err != nil {
			t.Errorf("%s: geo does not normalize: %v", c.Code, err)
		} else if g.Country != c.Code || g.Timezone != c.Timezone || g.Locale != c.Locale {
			t.Errorf("%s: normalize changed the row: %+v", c.Code, g)
		}
		got, ok := CountryInfo(c.Code)
		if !ok || got != c {
			t.Errorf("%s: CountryInfo = %+v, %v", c.Code, got, ok)
		}
		// The locale's region is the country itself, except where the table
		// documents an override.
		if parts := strings.Split(c.Locale, "-"); len(parts) == 2 && len(parts[1]) == 2 && parts[1] != c.Code && parts[1] != "US" {
			t.Errorf("%s: locale %q names another region", c.Code, c.Locale)
		}
		// Latin-American Spanish is reported as es-419, never es-<country>.
		if strings.HasPrefix(c.Locale, "es-") && c.Locale != "es-419" && c.Code != "ES" && c.Code != "GQ" {
			t.Errorf("%s: Spanish locale %q should be es-419", c.Code, c.Locale)
		}
		// UIFallback agrees with the interface locale Chrome resolves.
		ui := stealth.ChromeUILocale(c.Locale)
		fallback := strings.HasPrefix(ui, "en") && !strings.HasPrefix(c.Locale, "en")
		if c.UIFallback != fallback {
			t.Errorf("%s: UIFallback = %v but Chrome's interface locale for %s is %s", c.Code, c.UIFallback, c.Locale, ui)
		}
	}
}

func TestCountryTableKnownRows(t *testing.T) {
	cases := []Country{
		{"DE", "Europe/Berlin", "de-DE", false, false},
		{"US", "America/New_York", "en-US", true, false},
		{"IN", "Asia/Kolkata", "en-IN", false, false},
		{"CH", "Europe/Zurich", "de-CH", false, false},
		{"JP", "Asia/Tokyo", "ja-JP", false, false},
		{"BR", "America/Sao_Paulo", "pt-BR", true, false},
		{"RU", "Europe/Moscow", "ru-RU", true, false},
		{"AU", "Australia/Sydney", "en-AU", true, false},
		{"CA", "America/Toronto", "en-CA", true, false},
		{"FR", "Europe/Paris", "fr-FR", false, false},
		{"GB", "Europe/London", "en-GB", false, false},
		{"TW", "Asia/Taipei", "zh-TW", false, false},
		{"CN", "Asia/Shanghai", "zh-CN", true, false},
		{"MX", "America/Mexico_City", "es-419", true, false},
		{"UA", "Europe/Kyiv", "uk-UA", true, false},
		{"AR", "America/Argentina/Buenos_Aires", "es-419", false, false},
		{"PR", "America/Puerto_Rico", "es-419", false, false},
		{"ES", "Europe/Madrid", "es-ES", true, false},
		{"MU", "Indian/Mauritius", "en-MU", false, false},
		{"SC", "Indian/Mahe", "en-SC", false, false},
		{"TD", "Africa/Ndjamena", "fr-TD", false, false},
		{"AL", "Europe/Tirane", "sq-AL", false, false},
	}
	for _, want := range cases {
		got, ok := CountryInfo(want.Code)
		if !ok || got != want {
			t.Errorf("CountryInfo(%s) = %+v, %v; want %+v", want.Code, got, ok, want)
		}
	}
	for _, code := range []string{"", "de", "ZZ", "BV", "HM", "EU", "DEU"} {
		if c, ok := CountryInfo(code); ok {
			t.Errorf("CountryInfo(%q) = %+v, want absent", code, c)
		}
	}
	rows := Countries()
	rows[0].Code = "changed"
	if c, _ := CountryInfo("AD"); c.Code != "AD" {
		t.Error("Countries returned the table itself, not a copy")
	}
}
