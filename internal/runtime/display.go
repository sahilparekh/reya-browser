package runtime

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/config"
	"github.com/sahilparekh/reya-browser/internal/display"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// NoticeDisplay is the notice type of a session's virtual display.
const NoticeDisplay = "session.display"

// newDisplays makes the display manager from display.*: virtual displays live under the run
// directory (the data directory's run folder when there is none).
func (s *Service) newDisplays() (*display.Manager, error) {
	c := s.cfg.Display
	o := display.Options{Mode: c.Mode, Share: c.Share, Depth: c.Depth, Bus: s.bus, Logger: s.log}
	if w, h, ok := c.FixedSize(); ok {
		o.Size = display.Size{Width: w, Height: h}
	}
	o.Dir = DisplayDir(s.o.Dirs)
	if s.o.Display != nil {
		s.o.Display(&o)
	}
	return display.New(o)
}

// DisplayDir is where virtual displays keep their files and records: under the run directory, or
// the data directory's run folder when there is none.
func DisplayDir(d config.Dirs) string {
	run := d.Run
	if run == "" {
		run = filepath.Join(d.Data, "run")
	}
	return display.Dir(run)
}

// Displays returns the display manager.
func (s *Service) Displays() *display.Manager { return s.displays }

// prepareDisplay gives a headed launch on Linux without a desktop display its virtual display:
// sized like the persona's screen, its DISPLAY and XAUTHORITY for this browser only, Wayland
// kept out, and the supervisor told to end the browser if the display dies.
func (s *Service) prepareDisplay(ctx context.Context, rt *Session, p *session.Prep, cleanups *[]func()) error {
	lo := &p.Supervisor.Launch
	var screen display.Size
	rt.x.mu.Lock()
	if pe := rt.x.persona; pe != nil {
		screen = display.Size{Width: pe.Screen.Width, Height: pe.Screen.Height}
	}
	rt.x.mu.Unlock()
	lease, err := s.displays.Acquire(ctx, display.Request{Session: rt.id, Headless: lo.Headless, Screen: screen})
	if err != nil || lease == nil {
		return err
	}
	*cleanups = append(*cleanups, lease.Release)
	lo.Env = append(lo.Env, lease.Env()...)
	lo.UnsetEnv = append(lo.UnsetEnv, lease.UnsetEnv()...)
	lo.EngineArgs = append(lo.EngineArgs, lease.Args()...)
	p.Supervisor.Requires = lease

	size := lease.Size()
	text := fmt.Sprintf("the browser runs on the virtual display %s (Xvfb, %s)", lease.Display(), size)
	if lease.Mismatch() {
		text += fmt.Sprintf("; the persona's screen is %s, so pages see the display's size as the screen", screen)
	}
	if w, pos, changed := fitWindow(lo.Window, lo.Position, size); changed {
		text += fmt.Sprintf("; the window was shrunk from %dx%d to %dx%d to fit it", lo.Window.Width, lo.Window.Height, w.Width, w.Height)
		lo.Window, lo.Position = w, pos
	}
	p.Notice(NoticeDisplay, text)
	rt.x.mu.Lock()
	rt.x.vdisplay = lease
	// The persona keeps its own screen: a virtual display is not a real one to record.
	rt.x.observeScreen = false
	rt.x.mu.Unlock()
	return nil
}

// onVirtualDisplay reports whether the session's browser runs on a virtual display, where no
// person shares the screen.
func (rt *Session) onVirtualDisplay() bool {
	rt.x.mu.Lock()
	defer rt.x.mu.Unlock()
	return rt.x.vdisplay != nil
}

// fitWindow shrinks a window, and moves it, to fit a display. A zero window size is left to the
// browser.
func fitWindow(w browser.Size, pos *browser.Point, d display.Size) (browser.Size, *browser.Point, bool) {
	out := w
	if w.Width > d.Width {
		out.Width = d.Width
	}
	if w.Height > d.Height {
		out.Height = d.Height
	}
	changed := out != w
	if pos != nil {
		np := *pos
		np.X = max(0, min(np.X, d.Width-out.Width))
		np.Y = max(0, min(np.Y, d.Height-out.Height))
		if np != *pos {
			changed = true
		}
		pos = &np
	}
	return out, pos, changed
}
