package config

import (
	"strings"
	"testing"
)

// record.*: defaults, every source, normalization and refusals.
func TestRecordKeys(t *testing.T) {
	c := Default(testDirs(t))
	want := Record{Enabled: true, Thumbs: "off", Locators: true, RetentionDays: 7, MaxSessionMB: 256, ExportMaxMB: 1024, KeepNetwork: "meta"}
	if c.Record != want {
		t.Errorf("defaults = %+v", c.Record)
	}
	l, err := rload(t, "[record]\nenabled = false\nthumbs = \"Both\"\nlocators = false\nretention_days = 0\nmax_session_mb = 10\nexport_max_mb = 20\nkeep_network = \" BODIES \"\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := l.Config.Record; r.Enabled || r.Thumbs != "both" || r.Locators || r.RetentionDays != 0 || r.MaxSessionMB != 10 ||
		r.ExportMaxMB != 20 || r.KeepNetwork != "bodies" {
		t.Errorf("loaded = %+v", r)
	}
	l, err = rload(t, "", map[string]string{"REYA_BROWSER_RECORD_THUMBS": "after", "REYA_BROWSER_RECORD_KEEP_NETWORK": "off",
		"REYA_BROWSER_RECORD_ENABLED": "false"})
	if err != nil {
		t.Fatal(err)
	}
	if r := l.Config.Record; r.Thumbs != "after" || r.KeepNetwork != "off" || r.Enabled {
		t.Errorf("from the environment = %+v", r)
	}
	for _, tc := range []struct{ file, key string }{
		{"[record]\nthumbs = \"always\"\n", "record.thumbs"},
		{"[record]\nkeep_network = \"all\"\n", "record.keep_network"},
		{"[record]\nretention_days = -1\n", "record.retention_days"},
		{"[record]\nretention_days = 4000\n", "record.retention_days"},
		{"[record]\nmax_session_mb = 0\n", "record.max_session_mb"},
		{"[record]\nexport_max_mb = 70000\n", "record.export_max_mb"},
	} {
		if _, err := rload(t, tc.file, nil); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%q: err = %v, want one about %s", tc.file, err, tc.key)
		}
	}
}
