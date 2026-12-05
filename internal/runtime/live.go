package runtime

import (
	"context"
	"fmt"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tabs"
)

// What the dashboard's live view reaches. These are for the operator channel only: nothing an
// agent calls leads here, and nothing here is published as an event.

// browserOf returns the current browser of a session by id, or an error saying why there is none.
func (s *Service) browserOf(id string) (*Browser, error) {
	rt := s.runtimeOf(id)
	if rt == nil {
		return nil, action.New(session.CodeNotFound, fmt.Sprintf("there is no running session %q", id), "List the sessions again.")
	}
	b := rt.current()
	if b == nil {
		return nil, action.New(session.CodeNotFound, fmt.Sprintf("session %q has no browser running", rt.Name()),
			"Retry once the session has started.")
	}
	return b, nil
}

// LiveTab returns the protocol session of a tab of a session ("" means the active tab) and the
// tab's id, for the live view.
func (s *Service) LiveTab(id, tab string) (*cdp.Session, string, error) {
	b, err := s.browserOf(id)
	if err != nil {
		return nil, "", err
	}
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	tg, err := b.Tabs.Target(tab)
	if err != nil {
		return nil, tab, err
	}
	cs := tg.Session()
	if cs == nil {
		return nil, tab, action.New(session.CodeNotFound, "the tab is not attached", "Retry in a moment.")
	}
	return cs, tab, nil
}

// LiveTabs lists the tabs of a session, for the live view's tab strip.
func (s *Service) LiveTabs(id string) (tabs.TabsResult, error) {
	b, err := s.browserOf(id)
	if err != nil {
		return tabs.TabsResult{}, err
	}
	return b.Tabs.List(), nil
}

// Thumbnail returns a small JPEG of the active tab of a session, for the dashboard's session
// list. It only captures what the window shows; the page cannot observe it.
func (s *Service) Thumbnail(ctx context.Context, id string, quality int) ([]byte, error) {
	cs, _, err := s.LiveTab(id, "")
	if err != nil {
		return nil, err
	}
	yes, no := true, false
	q := int64(quality)
	res, err := cdproto.Call(ctx, cs, page.CaptureScreenshot, page.CaptureScreenshotParams{
		Format: page.CaptureScreenshotFormatJpeg, Quality: &q, FromSurface: &yes, CaptureBeyondViewport: &no,
		OptimizeForSpeed: &yes,
	})
	if err != nil {
		return nil, err
	}
	return res.Data, nil
}
