package runtime

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
)

func TestFitWindow(t *testing.T) {
	d := display.Size{Width: 1366, Height: 768}
	pt := func(x, y int) *browser.Point { return &browser.Point{X: x, Y: y} }
	for _, c := range []struct {
		w       browser.Size
		pos     *browser.Point
		wantW   browser.Size
		wantPos *browser.Point
		changed bool
	}{
		{browser.Size{Width: 1280, Height: 700}, pt(40, 30), browser.Size{Width: 1280, Height: 700}, pt(40, 30), false},
		{browser.Size{Width: 1280, Height: 700}, nil, browser.Size{Width: 1280, Height: 700}, nil, false},
		{browser.Size{Width: 1840, Height: 1000}, pt(30, 20), browser.Size{Width: 1366, Height: 768}, pt(0, 0), true},
		{browser.Size{Width: 1280, Height: 700}, pt(200, 100), browser.Size{Width: 1280, Height: 700}, pt(86, 68), true},
		{browser.Size{}, nil, browser.Size{}, nil, false},
	} {
		w, pos, changed := fitWindow(c.w, c.pos, d)
		if w != c.wantW || changed != c.changed || (pos == nil) != (c.wantPos == nil) || (pos != nil && *pos != *c.wantPos) {
			t.Errorf("fitWindow(%v, %v) = %v %v %v", c.w, c.pos, w, pos, changed)
		}
	}
}

// The service makes its display manager from display.*, under the run directory; on a desktop
// or macOS a session that does not choose gets a window, as before.
func TestServiceDisplays(t *testing.T) {
	root := t.TempDir()
	dirs := config.Dirs{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"),
		Cache: filepath.Join(root, "cache"), Run: filepath.Join(root, "run"), Logs: filepath.Join(root, "logs")}
	if err := dirs.Ensure(); err != nil {
		t.Fatal(err)
	}
	if got := DisplayDir(dirs); got != filepath.Join(dirs.Run, "display") {
		t.Errorf("display dir %s", got)
	}
	if got := DisplayDir(config.Dirs{Data: "/d"}); got != filepath.Join("/d", "run", "display") {
		t.Errorf("display dir without a run dir %s", got)
	}
	cfg := config.Default(dirs)
	cfg.Pace.Mode, cfg.Geo.Mode = "off", "off"
	cfg.Display.Mode, cfg.Display.Size = "off", "1600x900"
	var seen display.Options
	svc, err := New(context.Background(), Options{Config: cfg, Dirs: dirs, NoVault: true,
		Display: func(o *display.Options) { seen = *o }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		svc.Close(ctx)
	}()
	if seen.Mode != "off" || seen.Size != (display.Size{Width: 1600, Height: 900}) || seen.Depth != 24 || !seen.Share ||
		seen.Dir != DisplayDir(dirs) || seen.Bus == nil {
		t.Errorf("display options %+v", seen)
	}
	if svc.Displays() == nil || svc.Displays().Mode() != "off" {
		t.Error("no display manager")
	}
}
