package config

import (
	"strings"
	"testing"
)

// display.*: defaults, every source, normalization and refusals.
func TestDisplayKeys(t *testing.T) {
	c := Default(testDirs(t))
	if c.Display != (Display{Mode: "auto", Size: "auto", Depth: 24, Share: true}) {
		t.Errorf("defaults = %+v", c.Display)
	}
	if _, _, ok := c.Display.FixedSize(); ok {
		t.Error("auto is a fixed size")
	}
	l, err := rload(t, "[display]\nmode = \"Virtual\"\nsize = \" 1600X900 \"\ndepth = 30\nshare = false\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	d := l.Config.Display
	if d.Mode != "virtual" || d.Size != "1600x900" || d.Depth != 30 || d.Share {
		t.Errorf("loaded = %+v", d)
	}
	if w, h, ok := d.FixedSize(); !ok || w != 1600 || h != 900 {
		t.Errorf("fixed size %d %d %v", w, h, ok)
	}
	l, err = rload(t, "", map[string]string{"REYA_BROWSER_DISPLAY_MODE": "native", "REYA_BROWSER_DISPLAY_SIZE": "1366x768",
		"REYA_BROWSER_DISPLAY_SHARE": "false"})
	if err != nil {
		t.Fatal(err)
	}
	if d := l.Config.Display; d.Mode != "native" || d.Size != "1366x768" || d.Share {
		t.Errorf("from the environment = %+v", d)
	}
	for _, tc := range []struct{ file, key string }{
		{"[display]\nmode = \"xvfb\"\n", "display.mode"},
		{"[display]\nsize = \"big\"\n", "display.size"},
		{"[display]\nsize = \"1920\"\n", "display.size"},
		{"[display]\nsize = \"320x200\"\n", "display.size"},
		{"[display]\nsize = \"10000x1080\"\n", "display.size"},
		{"[display]\nsize = \"\"\n", "display.size"},
		{"[display]\ndepth = 16\n", "display.depth"},
		{"[display]\ndepth = 0\n", "display.depth"},
	} {
		if _, err := rload(t, tc.file, nil); err == nil || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%q: err = %v, want one about %s", tc.file, err, tc.key)
		}
	}
}
