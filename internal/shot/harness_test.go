package shot

import (
	"context"
	"image"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/browserslot"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/launcher/chrometest"
	"github.com/sahilparekh/reya-browser/internal/targets"
	"github.com/sahilparekh/reya-browser/internal/testsite"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// slow scales fixed deadlines on CI machines, which can be several times
// slower than a workstation.
func slow(d time.Duration) time.Duration {
	if os.Getenv("CI") != "" {
		return 3 * d
	}
	return d
}

// env is one real headless browser with the fixture site, shared by the
// subtests of one test.
type env struct {
	site *testsite.Site
	b    *launcher.Browser
	m    *targets.Manager
	w    *worlds.Registry
}

func newEnv(t *testing.T, pages map[string]string) *env {
	t.Helper()
	return newEnvArgs(t, pages)
}

func newEnvArgs(t *testing.T, pages map[string]string, args ...string) *env {
	t.Helper()
	chrometest.Require(t)
	browserslot.Acquire(t)
	site := testsite.Start(t)
	for path, body := range pages {
		host, p, _ := strings.Cut(path, "/")
		b := body
		site.HandleFunc(host, "/"+p, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(b))
		})
	}
	lo := chrometest.Options(t, site)
	lo.ExtraArgs = append(lo.ExtraArgs, args...)
	if len(args) > 0 {
		lo.AllowUnsafeArgs = true
	}
	b := chrometest.Launch(t, lo)
	e := &env{site: site, b: b}
	var err error
	if e.w, err = worlds.New(b.Conn(), worlds.RandomName(), worlds.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.w.Close)
	e.m = targets.New(b.Conn(), targets.Options{OnAttach: func(tg *targets.Target) {
		if tg.Type() == "page" || tg.Type() == "iframe" {
			e.w.Track(tg.Session())
		}
	}})
	t.Cleanup(e.m.Close)
	if err := e.m.Start(tctx(t)); err != nil {
		t.Fatal(err)
	}
	return e
}

func tctx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), slow(60*time.Second))
	t.Cleanup(cancel)
	return ctx
}

// open opens a tab on url and waits until it has loaded and its cross-site
// frames (want of them) are attached.
func (e *env) open(t *testing.T, url string, frames int, o targets.OpenOptions) *cdp.Session {
	t.Helper()
	ctx := tctx(t)
	tg, err := e.m.Open(ctx, "", o)
	// A tab whose preparation did not finish in time is closed and the open fails; on a
	// machine still busy with the last case's tab that is the outcome to try again after.
	for try := 0; err != nil && strings.Contains(err.Error(), "TAB_CLOSED") && try < 3; try++ {
		t.Logf("open tab: %v; trying again", err)
		time.Sleep(slow(time.Second))
		tg, err = e.m.Open(ctx, "", o)
	}
	if err != nil {
		t.Fatalf("open tab: %v", err)
	}
	s := tg.Session()
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), slow(5*time.Second))
		defer cancel()
		_ = e.b.Conn().Browser().Call(cctx, "Target.closeTarget", map[string]any{"targetId": tg.ID()}, nil)
	})
	e.nav(t, s, url, frames)
	return s
}

func (e *env) nav(t *testing.T, s *cdp.Session, url string, frames int) {
	t.Helper()
	ctx := tctx(t)
	loaded := s.Listen(page.LoadEventFired.Method)
	defer loaded.Close()
	res, err := cdproto.Call(ctx, s, page.Navigate, page.NavigateParams{URL: url})
	if err != nil || res.ErrorText != "" {
		t.Fatalf("navigate %s: %v %s", url, err, res.ErrorText)
	}
	select {
	case <-loaded.C():
	case <-ctx.Done():
		t.Fatalf("navigate %s: no load event", url)
	}
	deadline := time.Now().Add(slow(20 * time.Second))
	for {
		n := len(children(s))
		var ready bool
		_ = e.w.CallValue(ctx, s, "", `function(){return document.readyState==='complete' && !!document.fonts && document.fonts.status==='loaded'}`, nil, &ready)
		if n >= frames && ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d cross-site frames attached, want %d (ready %v)", url, n, frames, ready)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Each cross-site frame must have loaded too.
	for _, c := range children(s) {
		for {
			var ready bool
			_ = e.w.CallValue(ctx, c, "", `function(){return document.readyState==='complete'}`, nil, &ready)
			if ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: a cross-site frame did not load", url)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// eval runs a function in the isolated world of the session's main frame.
func (e *env) eval(t *testing.T, s *cdp.Session, fn string, out any) {
	t.Helper()
	if err := e.w.CallValue(tctx(t), s, "", fn, nil, out); err != nil {
		t.Fatalf("eval %s: %v", fn, err)
	}
}

func worldsOpts() worlds.CallOptions { return worlds.CallOptions{} }

func bboxOf(img image.Image, match func(r, g, b uint32) bool) (image.Rectangle, int) {
	var bb image.Rectangle
	n := 0
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := img.At(x, y).RGBA()
			if match(r>>8, g>>8, bl>>8) {
				n++
				bb = bb.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	return bb, n
}
