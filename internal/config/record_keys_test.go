package config

import (
	"strings"
	"testing"
)

// record.*: defaults, every source, normalization and refusals.
func TestRecordKeys(t *testing.T) {
	c := Default(testDirs(t))
	want := Record{Enabled: true, Thumbs: "off", Locators: true, RetentionDays: 7, MaxSessionMB: 256, ExportMaxMB: 1024, KeepNetwork: "meta",
		ReplayTimeoutMS: 10000, ReplayMaxSteps: 200, DOMRateKB: 256, DOMMaxMB: 256}
	if c.Record != want {
		t.Errorf("defaults = %+v", c.Record)
	}
	l, err := rload(t, "[record]\nenabled = false\nthumbs = \"Both\"\nlocators = false\nretention_days = 0\nmax_session_mb = 10\nexport_max_mb = 20\nkeep_network = \" BODIES \"\nreplay_timeout_ms = 2500\nreplay_max_steps = 50\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := l.Config.Record; r.Enabled || r.Thumbs != "both" || r.Locators || r.RetentionDays != 0 || r.MaxSessionMB != 10 ||
		r.ExportMaxMB != 20 || r.KeepNetwork != "bodies" || r.ReplayTimeoutMS != 2500 || r.ReplayMaxSteps != 50 {
		t.Errorf("loaded = %+v", r)
	}
	l, err = rload(t, "", map[string]string{"REYA_BROWSER_RECORD_THUMBS": "after", "REYA_BROWSER_RECORD_KEEP_NETWORK": "off",
		"REYA_BROWSER_RECORD_ENABLED": "false", "REYA_BROWSER_RECORD_REPLAY_MAX_STEPS": "7"})
	if err != nil {
		t.Fatal(err)
	}
	if r := l.Config.Record; r.Thumbs != "after" || r.KeepNetwork != "off" || r.Enabled || r.ReplayMaxSteps != 7 {
		t.Errorf("from the environment = %+v", r)
	}
	for _, tc := range []struct{ file, key string }{
		{"[record]\nthumbs = \"always\"\n", "record.thumbs"},
		{"[record]\nkeep_network = \"all\"\n", "record.keep_network"},
		{"[record]\nretention_days = -1\n", "record.retention_days"},
		{"[record]\nretention_days = 4000\n", "record.retention_days"},
		{"[record]\nmax_session_mb = 0\n", "record.max_session_mb"},
		{"[record]\nexport_max_mb = 70000\n", "record.export_max_mb"},
		{"[record]\nreplay_timeout_ms = 100\n", "record.replay_timeout_ms"},
		{"[record]\nreplay_max_steps = 0\n", "record.replay_max_steps"},
		{"[record]\nreplay_max_steps = 5000\n", "record.replay_max_steps"},
		{"[record]\nvisual = \"video\"\n", "record.visual"},
		{"[record]\nvisual = \"dom\"\nthumbs = \"after\"\n", "record.visual"},
		{"[record]\nvisual = \"off\"\nthumbs = \"both\"\n", "record.visual"},
		{"[record]\ndom_rate_kb = 8\n", "record.dom_rate_kb"},
		{"[record]\ndom_max_mb = 0\n", "record.dom_max_mb"},
	} {
		if _, err := rload(t, tc.file, nil); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%q: err = %v, want one about %s", tc.file, err, tc.key)
		}
	}
}

// record.visual: one setting for screenshots and the DOM recording, with record.thumbs still
// working on its own.
func TestRecordVisual(t *testing.T) {
	for _, tc := range []struct {
		file, visual, thumbs string
		dom                  bool
	}{
		{"", "off", "off", false},
		{"[record]\nthumbs = \"after\"\nvisual = \"\"\n", "screenshots", "after", false},
		{"[record]\nthumbs = \"after\"\n", "screenshots", "after", false},
		{"[record]\nthumbs = \"both\"\n", "screenshots", "both", false},
		{"[record]\nvisual = \"screenshots\"\n", "screenshots", "after", false},
		{"[record]\nvisual = \"Both\"\nthumbs = \"both\"\n", "both", "both", true},
		{"[record]\nvisual = \"both\"\n", "both", "after", true},
		{"[record]\nvisual = \"dom\"\n", "dom", "off", true},
		{"[record]\nvisual = \"off\"\n", "off", "off", false},
	} {
		l, err := rload(t, tc.file, nil)
		if err != nil {
			t.Fatalf("%q: %v", tc.file, err)
		}
		r := l.Config.Record
		if r.VisualMode() != tc.visual || r.Thumbs != tc.thumbs || r.DOM() != tc.dom || r.ThumbsMode() != tc.thumbs {
			t.Errorf("%q: visual %s thumbs %s dom %v", tc.file, r.Visual, r.Thumbs, r.DOM())
		}
	}
	l, err := rload(t, "", map[string]string{"REYA_BROWSER_RECORD_VISUAL": "dom", "REYA_BROWSER_RECORD_DOM_RATE_KB": "64", "REYA_BROWSER_RECORD_DOM_MAX_MB": "32"})
	if err != nil {
		t.Fatal(err)
	}
	if r := l.Config.Record; !r.DOM() || r.DOMRateKB != 64 || r.DOMMaxMB != 32 {
		t.Errorf("from the environment = %+v", r)
	}
	// Unvalidated, or set after validation: Thumbs alone still turns screenshots on.
	if r := (Record{Thumbs: "both"}); r.ThumbsMode() != "both" || r.DOM() {
		t.Errorf("unvalidated = %s %v", r.ThumbsMode(), r.DOM())
	}
	c := Default(testDirs(t))
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Record.Thumbs = "both"; c.Record.ThumbsMode() != "both" {
		t.Errorf("thumbs set after validation = %s", c.Record.ThumbsMode())
	}
}
