//go:build windows

package page

import (
	"context"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/browser"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"golang.org/x/sys/windows"
)

var (
	user32              = windows.NewLazySystemDLL("user32.dll")
	createWindowEx      = user32.NewProc("CreateWindowExW")
	showWindow          = user32.NewProc("ShowWindow")
	setForegroundWindow = user32.NewProc("SetForegroundWindow")
	getMessage          = user32.NewProc("GetMessageW")
	translateMessage    = user32.NewProc("TranslateMessage")
	dispatchMessage     = user32.NewProc("DispatchMessageW")
	postThreadMessage   = user32.NewProc("PostThreadMessageW")
	destroyWindow       = user32.NewProc("DestroyWindow")
)

// coverScreen opens a maximized window of this process, another application to the browser, in
// front of everything, as a person's own program would be.
func coverScreen(t *testing.T) windows.HWND {
	t.Helper()
	const overlappedWindow, maximize, minimize, wmQuit = 0x00CF0000, 3, 6, 0x0012
	type opened struct {
		h   windows.HWND
		tid uint32
		err error
	}
	up, down := make(chan opened, 1), make(chan struct{})
	go func() {
		defer close(down)
		runtime.LockOSThread() // a window belongs to the thread that made it
		defer runtime.UnlockOSThread()
		class, _ := syscall.UTF16PtrFromString("STATIC")
		title, _ := syscall.UTF16PtrFromString("Covering window")
		h, _, err := createWindowEx.Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)), overlappedWindow,
			0, 0, 800, 600, 0, 0, 0, 0)
		if h == 0 {
			up <- opened{err: err}
			return
		}
		// Minimized first: Chrome looks at what covers it again when a window is restored.
		for _, how := range []uintptr{maximize, minimize, maximize} {
			_, _, _ = showWindow.Call(h, how)
		}
		_, _, _ = setForegroundWindow.Call(h)
		up <- opened{h: windows.HWND(h), tid: windows.GetCurrentThreadId()}
		var msg [64]byte // a MSG is 48 bytes
		for {
			if r, _, _ := getMessage.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0); int32(r) <= 0 {
				break
			}
			_, _, _ = translateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			_, _, _ = dispatchMessage.Call(uintptr(unsafe.Pointer(&msg)))
		}
		_, _, _ = destroyWindow.Call(h)
	}()
	o := <-up
	if o.err != nil {
		t.Fatalf("open a window: %v", o.err)
	}
	t.Cleanup(func() {
		_, _, _ = postThreadMessage.Call(uintptr(o.tid), wmQuit, 0, 0)
		<-down
	})
	return o.h
}

// A browser window another application's window covers takes input, and stays behind it. The first
// run leaves on the Chrome feature every launch turns off, to show that the window is covered: its
// page is hidden then, and input refused.
func TestCoveredWindowTakesInput(t *testing.T) {
	if os.Getenv("REYA_TEST_STEALTH_HEADED") != "1" {
		t.Skip("set REYA_TEST_STEALTH_HEADED=1 to run the headed checks (opens a browser window)")
	}
	cover := func(t *testing.T) (*Page, windows.HWND) {
		chrometest.Require(t)
		browserslot.Acquire(t)
		s := testsite.Start(t)
		lo := chrometest.Options(t, s)
		lo.Headless = false
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		b, err := launcher.Launch(ctx, lo)
		if err != nil {
			t.Fatalf("launch Chrome: %v", err)
		}
		t.Cleanup(func() { _, _ = b.Close(context.Background(), launcher.CloseOptions{}) })
		e := envOn(t, s, b)
		p := e.open(t, site+"/act/keys.html", func(o *Options) { o.Activation = ActivateInWindow })
		if _, err := cdproto.Call(tctx(t), p.s.Conn().Browser(), target.ActivateTarget, target.ActivateTargetParams{TargetID: p.s.TargetID()}); err != nil {
			t.Fatal(err)
		}
		eventually(t, 10*time.Second, func() bool { return !isHidden(t, p) })
		return p, coverScreen(t)
	}
	covered := false
	t.Run("FeatureOn", func(t *testing.T) {
		off := browser.DisabledFeatures
		browser.DisabledFeatures = []string{"RenderDocument"}
		defer func() { browser.DisabledFeatures = off }()
		p, _ := cover(t)
		start := time.Now()
		for !isHidden(t, p) {
			if time.Since(start) > 15*time.Second {
				t.Skip("Chrome does not hide the covered window on this desktop, so nothing is tested")
			}
			time.Sleep(50 * time.Millisecond)
		}
		covered = true
		t.Logf("the page was hidden %v after its window was covered", time.Since(start).Round(time.Millisecond))
		err := mustFail(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#btn"}}), action.CodeTabHidden)
		t.Logf("a click: %v", err)
	})
	if !covered {
		t.Skip("the window could not be covered")
	}
	t.Run("AsLaunched", func(t *testing.T) {
		p, front := cover(t)
		time.Sleep(3 * time.Second) // far longer than the page took to be hidden above
		if isHidden(t, p) {
			t.Error("the page of a covered window is hidden")
		}
		mustOK(t, p.Click(tctx(t), ClickOptions{Locator: Locator{Target: "#btn"}}))
		mustOK(t, p.Fill(tctx(t), FillOptions{Locator: Locator{Target: "#field"}, Text: "typed behind"}))
		var got string
		evalIso(t, p, `function(){return document.getElementById('field').value+' '+document.getElementById('log').textContent}`, &got)
		if !strings.HasPrefix(got, "typed behind ") || !strings.Contains(got, `"trusted":true`) {
			t.Errorf("the page got: %.300s", got)
		}
		if now := windows.GetForegroundWindow(); now != front {
			t.Errorf("the window in front changed from %#x to %#x: the browser was raised", front, now)
		}
	})
}

func isHidden(t *testing.T, p *Page) bool {
	t.Helper()
	var hidden bool
	evalIso(t, p, jsHidden, &hidden)
	return hidden
}
