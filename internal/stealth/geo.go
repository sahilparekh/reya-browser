package stealth

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Geo sources (Geo.Source).
const (
	// GeoManual: the caller supplied the location.
	GeoManual = "manual"
)

// Geo is where the person behind a profile appears to be. A persona takes its
// time zone and language from it. Every field is optional except that a
// time zone or a locale must be present; coordinates come as a pair.
type Geo struct {
	// Timezone is an IANA zone name ("Europe/Berlin").
	Timezone string `json:"timezone,omitempty"`
	// Locale is a BCP 47 locale ("de-DE"), stored in the form browsers
	// report (see BrowserLocale).
	Locale string `json:"locale,omitempty"`
	// Country is an ISO 3166-1 alpha-2 code ("DE"). When empty it is taken
	// from the locale's region, if it has one.
	Country string `json:"country,omitempty"`
	// City is informational.
	City string `json:"city,omitempty"`
	// Lat and Lon are the coordinates in degrees; both or neither.
	Lat *float64 `json:"lat,omitempty"`
	Lon *float64 `json:"lon,omitempty"`
	// AccuracyM is the radius of the coordinates in meters.
	AccuracyM int `json:"accuracy_m,omitempty"`
	// Source names where the location came from (GeoManual, or a provider's
	// name). Empty means GeoManual.
	Source string `json:"source,omitempty"`
}

// GeoProvider resolves an IP address to a location. It is the seam for a
// lookup that runs locally (an offline database) or through the session's
// proxy; none is built in yet. A caller that knows the location passes a Geo
// to Derive directly.
type GeoProvider interface {
	// Name identifies the provider in Geo.Source.
	Name() string
	// Lookup returns the location of ip.
	Lookup(ctx context.Context, ip netip.Addr) (Geo, error)
}

// Normalize checks g and returns it with canonical spelling: the locale in
// BCP 47 casing, the country in upper case (filled from the locale's region
// when missing), Source defaulted to GeoManual.
func (g Geo) Normalize() (Geo, error) {
	bad := func(format string, a ...any) (Geo, error) {
		return Geo{}, action.New(CodeGeoInvalid, fmt.Sprintf(format, a...),
			"Give an IANA time zone (Europe/Berlin), a BCP 47 locale (de-DE), an ISO country code (DE) and coordinates in degrees.")
	}
	if g.Timezone == "" && g.Locale == "" {
		return bad("a location needs a time zone or a locale")
	}
	if g.Timezone != "" {
		if err := CheckTimezone(g.Timezone); err != nil {
			return bad("%v", err)
		}
	}
	localeRegion := ""
	if g.Locale != "" {
		c, err := CanonicalLocale(g.Locale)
		if err != nil {
			return bad("%v", err)
		}
		_, _, localeRegion = localeParts(c)
		l, err := BrowserLocale(c)
		if err != nil {
			return bad("%v", err)
		}
		g.Locale = l
	}
	g.Country = strings.ToUpper(strings.TrimSpace(g.Country))
	if g.Country == "" && len(localeRegion) == 2 {
		g.Country = localeRegion
	}
	if g.Country != "" && (len(g.Country) != 2 || !isAlpha(g.Country)) {
		return bad("country %q is not a two-letter ISO 3166 code", g.Country)
	}
	if (g.Lat == nil) != (g.Lon == nil) {
		return bad("give both latitude and longitude, or neither")
	}
	if g.Lat != nil {
		if math.IsNaN(*g.Lat) || *g.Lat < -90 || *g.Lat > 90 || math.IsNaN(*g.Lon) || *g.Lon < -180 || *g.Lon > 180 {
			return bad("coordinates %v,%v are out of range", *g.Lat, *g.Lon)
		}
	}
	if g.AccuracyM < 0 {
		return bad("accuracy %d m is negative", g.AccuracyM)
	}
	g.City = strings.TrimSpace(g.City)
	if g.Source == "" {
		g.Source = GeoManual
	}
	return g, nil
}
