package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/shot"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// screenshot captures the viewport, the whole page or one element. Every field that received
// a secret, every node holding a known secret value, and every password or one-time-code field
// is painted over before the image leaves the page engine; there is no way to ask for an
// unmasked image.
func (a *Agent) screenshot(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.ScreenshotParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Read, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.screenshotCore(ctx, b, p)
	})
}

func (a *Agent) screenshotCore(ctx context.Context, b *runtime.Browser, p tools.ScreenshotParams) (*tools.Result, error) {
	pg, tab, err := b.Page(p.Tab)
	if err != nil {
		return nil, err
	}
	if err := b.Tabs.Blocked(tab); err != nil {
		return nil, err
	}
	o := a.shotOptions(b.Session().Headless(), p)
	img, ar := pg.Screenshot(ctx, o)
	r := fromAction(ar)
	r.Tab = tab
	if ar.Error != nil || img == nil {
		return r, nil
	}
	r.Data = nil
	return a.shotResult(b, r, img, p.Save)
}

// shotOptions maps the tool's parameters and the configured caps onto the page engine's. A
// headed browser draws nothing for a hidden tab, so the capture is refused at once there; a
// headless one renders background tabs and the capture is tried.
func (a *Agent) shotOptions(headless bool, p tools.ScreenshotParams) page.ScreenshotOptions {
	cfg := a.svc.Config().Shots
	o := page.ScreenshotOptions{Scope: shot.ScopeViewport, Format: shot.Format(p.Format), Quality: p.Quality,
		MaxDim: cfg.MaxDim, MaxBytes: cfg.MaxBytes, Marks: p.Marks, Hidden: shot.HiddenRefuse}
	if headless {
		o.Hidden = shot.HiddenTry
	}
	switch {
	case strings.TrimSpace(p.Target) != "":
		o.Scope, o.Locator = shot.ScopeElement, page.Locator{Target: p.Target}
	case p.FullPage:
		o.Scope = shot.ScopeFull
	}
	return o
}

// shotResult attaches the image, says what was painted over and what changed on the way, and
// saves a copy when asked.
func (a *Agent) shotResult(b *runtime.Browser, r *tools.Result, img *shot.Image, save bool) (*tools.Result, error) {
	mime := "image/" + string(img.Format)
	r.Image = &tools.Image{MIME: mime, Data: img.Data}
	masked := make([][4]int, 0, len(img.Masked))
	for _, m := range img.Masked {
		masked = append(masked, [4]int{m.Min.X, m.Min.Y, m.Dx(), m.Dy()})
	}
	data := map[string]any{"format": string(img.Format), "width": img.Width, "height": img.Height,
		"bytes": len(img.Data), "masked": masked}
	if img.Truncated {
		data["truncated"] = true
	}
	r.Data = data
	if len(masked) > 0 {
		r.Notices = append(r.Notices, tools.Notice{Type: "screenshot.masked",
			Text: fmt.Sprintf("%d area(s) that may show a secret or a password were painted over (data.masked lists them as x, y, width, height)", len(masked))})
	}
	for _, n := range img.Notes {
		r.Notices = append(r.Notices, tools.Notice{Type: "screenshot", Text: n})
	}
	if img.BeyondViewport {
		r.Notices = append(r.Notices, tools.Notice{Type: "screenshot",
			Text: "the capture reached beyond the viewport, which sends the page one window resize event"})
	}
	if save {
		path, err := saveShot(b, img)
		if err != nil {
			return nil, err
		}
		r.Artifacts = append(r.Artifacts, tools.Artifact{Kind: "screenshot", Path: path, Bytes: int64(len(img.Data)), MIME: mime})
	}
	return r, nil
}

// saveShot writes an image to the session's export folder.
func saveShot(b *runtime.Browser, img *shot.Image) (string, error) {
	dir := b.Session().ExportDir()
	if dir == "" {
		return "", action.New(tools.CodeInvalidParams, "this session has no export folder", "Take the screenshot without save.")
	}
	ext := "." + string(img.Format)
	if img.Format == shot.JPEG {
		ext = ".jpg"
	}
	path := filepath.Join(dir, "screenshot-"+time.Now().UTC().Format("20060102-150405.000")+ext)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", action.Wrap(err, shot.CodeFailed, "the screenshot could not be saved", "Take it without save.")
	}
	_, err = f.Write(img.Data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", action.Wrap(err, shot.CodeFailed, "the screenshot could not be saved", "Take it without save.")
	}
	return path, nil
}
