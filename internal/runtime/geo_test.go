package runtime

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/stealth"
	"github.com/sahilparekh/reya-browser/internal/stealth/geo"
)

// A profile's persona follows the proxy's country only when it never had a location, or its
// policy is follow; a pinned persona and one located elsewhere under warn are kept.
func TestRelocateRespectsChoiceAndPolicy(t *testing.T) {
	now := time.Now()
	de := &stealth.Geo{Country: "DE", Timezone: "Europe/Berlin", Locale: "de-DE", Source: "test"}
	mk := func(g *stealth.Geo, pinned bool, policy string) *stealth.Persona {
		p, err := stealth.Derive(stealth.Host{OS: "linux", Arch: "x64"}, stealth.DeriveOptions{Seed: 7, Now: now, Geo: g, Pinned: pinned, GeoPolicy: policy})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	jp := &stealth.Geo{Country: "JP", Timezone: "Asia/Tokyo", Locale: "ja-JP", Source: "test"}
	for _, c := range []struct {
		name  string
		p     *stealth.Persona
		moved bool
	}{
		{"never located", mk(nil, false, ""), true},
		{"pinned", mk(jp, true, ""), false},
		{"elsewhere, warn", mk(jp, false, stealth.GeoPolicyWarn), false},
		{"elsewhere, follow", mk(jp, false, stealth.GeoPolicyFollow), true},
		{"already there", mk(de, false, stealth.GeoPolicyFollow), false},
	} {
		moved, err := relocate(c.p, de, false, now)
		if err != nil || moved != c.moved {
			t.Errorf("%s: moved %v, err %v", c.name, moved, err)
		}
		if moved && c.p.Timezone != "Europe/Berlin" {
			t.Errorf("%s: time zone %s", c.name, c.p.Timezone)
		}
	}
	if r := geoReason(fmt.Errorf("x: %w", context.DeadlineExceeded)); r != "timed out" {
		t.Error(r)
	}
	if o := GeoOptions("/c", "offline", ""); o.Mode != geo.ModeNever || o.Dir != filepath.Join("/c", "geo") {
		t.Errorf("%+v", o)
	}
}
