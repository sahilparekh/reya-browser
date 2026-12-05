package stealth

import (
	"context"
	"net/netip"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func TestGeoNormalize(t *testing.T) {
	g, err := Geo{Timezone: "Europe/Zurich", Locale: "de_ch", City: " Zürich "}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if g.Locale != "de-CH" || g.Country != "CH" || g.City != "Zürich" || g.Source != GeoManual {
		t.Errorf("%+v", g)
	}
	g, _ = Geo{Locale: "es-419", Country: "mx", Source: "dbip"}.Normalize()
	if g.Country != "MX" || g.Source != "dbip" {
		t.Errorf("%+v", g)
	}
	g, _ = Geo{Locale: "es-419"}.Normalize()
	if g.Country != "" {
		t.Errorf("a numeric region is not a country: %+v", g)
	}
	if _, err := (Geo{Timezone: "UTC", AccuracyM: -1}).Normalize(); action.CodeOf(err) != CodeGeoInvalid {
		t.Errorf("negative accuracy: %v", err)
	}
}

// staticProvider stands in for a future lookup (offline database or a
// request through the proxy).
type staticProvider struct{ g Geo }

func (s staticProvider) Name() string { return "static" }
func (s staticProvider) Lookup(context.Context, netip.Addr) (Geo, error) {
	g := s.g
	g.Source = s.Name()
	return g, nil
}

func TestGeoProviderFeedsDerive(t *testing.T) {
	var prov GeoProvider = staticProvider{Geo{Timezone: "Asia/Tokyo", Locale: "ja-JP", Lat: ptr(35.68), Lon: ptr(139.69)}}
	g, err := prov.Lookup(context.Background(), netip.MustParseAddr("203.0.113.7"))
	if err != nil {
		t.Fatal(err)
	}
	p := derive(t, linuxPC, DeriveOptions{Seed: 2, Geo: &g})
	if p.Timezone != "Asia/Tokyo" || p.Locale != "ja-JP" || p.Geo.Source != "static" || p.Geo.Country != "JP" {
		t.Errorf("%+v %+v", p, p.Geo)
	}
}
