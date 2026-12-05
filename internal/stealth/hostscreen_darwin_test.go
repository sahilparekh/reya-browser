package stealth

import (
	"context"
	"testing"
)

// AppKit's frames (bottom-left origin) become the screen a page sees: the
// menu bar above the available area, the Dock below it.
func TestHostFrameScreen(t *testing.T) {
	f := hostFrame{W: 1710, H: 1107, VX: 0, VY: 80, VW: 1710, VH: 993, DPR: 2, P3: true, EDR: 16}
	got, ok := f.screen()
	want := Screen{Width: 1710, Height: 1107, AvailWidth: 1710, AvailHeight: 993, AvailTop: 34, DPR: 2, ColorDepth: 30}
	if !ok || got != want {
		t.Errorf("got %+v %v, want %+v", got, ok, want)
	}
	// An sRGB monitor with the Dock on the left.
	f = hostFrame{W: 2560, H: 1440, VX: 70, VY: 0, VW: 2490, VH: 1415, DPR: 1}
	got, _ = f.screen()
	want = Screen{Width: 2560, Height: 1440, AvailWidth: 2490, AvailHeight: 1415, AvailLeft: 70, AvailTop: 25, DPR: 1, ColorDepth: 24}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if _, ok := (hostFrame{}).screen(); ok {
		t.Error("an empty reading was accepted")
	}
}

// The real display of this Mac, when there is one to read: a plausible
// screen with its available area inside it.
func TestReadHostScreen(t *testing.T) {
	s, ok := readHostScreen(context.Background())
	if !ok {
		t.Skip("no display could be read (no window server session)")
	}
	if err := checkScreen(s); err != nil {
		t.Errorf("%+v: %v", s, err)
	}
	t.Logf("this Mac's display: %+v", s)
}
