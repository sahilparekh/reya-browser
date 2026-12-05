package agent

import (
	"context"
	"net/http"
	"testing"

	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
)

func TestPaceOverrideAndObservation(t *testing.T) {
	ctx := context.Background()
	if paceOverride(withPace(ctx, "strict")) != pace.LevelStrict || paceOverride(withPace(ctx, "off")) != "" ||
		paceOverride(withPace(ctx, "")) != "" {
		t.Error("withPace accepts only standard and strict")
	}
	h := http.Header{}
	h.Set("Cf-Mitigated", "challenge")
	d := runtime.Document{Seq: 3, URL: "https://app.test/x?token=[redacted]", Status: 403, Header: h}
	o := observation(d, page.Facts{URL: "https://app.test/x?token=abc#top", Title: "Just a moment..."}, "https://app.test/x")
	if o.Status != 403 || o.Header.Get("Cf-Mitigated") != "challenge" {
		t.Errorf("the document answer of this page was not used: %+v", o)
	}
	if v := pace.Classify(o); v.Kind != pace.WallChallenge {
		t.Errorf("verdict %+v", v)
	}
	// The page moved on since that answer: its status says nothing about this page.
	o = observation(d, page.Facts{URL: "https://app.test/elsewhere"}, "")
	if o.Status != 0 || o.Header != nil {
		t.Errorf("a stale answer was used: %+v", o)
	}
}
