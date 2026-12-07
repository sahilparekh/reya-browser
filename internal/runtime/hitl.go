package runtime

import (
	"context"
	"fmt"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/cdproto/target"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/hitl"
	"github.com/sahilparekh/reya-browser/internal/session"
)

// CookieNames lists the browser's cookies by name and domain. Values are dropped as soon as the
// browser's answer is read: nothing here can return one.
func (b *Browser) CookieNames(ctx context.Context) ([]hitl.CookieName, error) {
	if b.inst == nil || b.inst.Browser == nil {
		return nil, action.New(session.CodeNotFound, "the session's browser is not running", "Retry in a moment.")
	}
	res, err := cdproto.Call(ctx, b.inst.Browser.Conn().Browser(), storage.GetCookies, storage.GetCookiesParams{})
	if err != nil {
		return nil, err
	}
	out := make([]hitl.CookieName, 0, len(res.Cookies))
	for _, c := range res.Cookies {
		if c == nil {
			continue
		}
		out = append(out, hitl.CookieName{Name: c.Name, Domain: c.Domain})
		c.Value = ""
	}
	return out, nil
}

// TabStates returns what every tab shows (address and title), for conditions.
func (b *Browser) TabStates() []hitl.Tab {
	ls := b.Tabs.List()
	out := make([]hitl.Tab, 0, len(ls.Tabs))
	for _, t := range ls.Tabs {
		out = append(out, hitl.Tab{URL: t.URL, Title: t.Title})
	}
	return out
}

// ShownTabStates is TabStates as an agent may see each tab's address and title (Shown): what a
// condition the agent wrote is asked of. A stored value outside its secret's own sites is not
// labelled for the condition to find; the tab is struck, as when a result would show it.
func (b *Browser) ShownTabStates() []hitl.Tab {
	ls := b.Tabs.List()
	out := make([]hitl.Tab, 0, len(ls.Tabs))
	for _, t := range ls.Tabs {
		out = append(out, hitl.Tab{URL: b.ShownAt(t.ID, t.URL, t.URL), Title: b.ShownAt(t.ID, titleAt(t), t.Title)})
	}
	return out
}

// raiseWindow brings the window of the session's active tab, with that tab shown, in front of
// other applications. It is the one place the service raises a window on purpose: a person asked
// to take the session over.
func (b *Browser) raiseWindow(ctx context.Context) error {
	tg, err := b.Tabs.Target("")
	if err != nil {
		return err
	}
	if _, err := cdproto.Call(ctx, b.inst.Browser.Conn().Browser(), target.ActivateTarget,
		target.ActivateTargetParams{TargetID: tg.ID()}); err != nil {
		return err
	}
	if s := tg.Session(); s != nil {
		_, _ = cdproto.Call(ctx, s, page.BringToFront, cdproto.Empty{})
	}
	return nil
}

// Takeover hands a session with a window to the person at this machine: it pauses the session
// as the operator (stopping a driving call that runs) and brings its window to the front. A
// session without a window cannot be shown, and is refused before anything changes.
func (s *Service) Takeover(ctx context.Context, c session.Caller, ref, reason string) (session.PauseInfo, error) {
	ss := s.findSession(ref)
	if ss == nil {
		return session.PauseInfo{}, action.New(session.CodeNotFound, fmt.Sprintf("there is no session %q", ref),
			"List the sessions with `reya-browser status`.")
	}
	if ss.Info().Headless {
		return session.PauseInfo{}, action.New(session.CodeHeadless,
			fmt.Sprintf("session %q runs without a window, so there is nothing to bring to the front", ss.Name()),
			"Take it over in the dashboard's live view instead (`reya-browser dashboard "+ss.Name()+" --open`), "+
				"or pause it (`reya-browser session pause`).")
	}
	if reason == "" {
		reason = "a person took the browser over"
	}
	info, _, err := s.mgr.Pause(ctx, c, ss.ID(), session.PauseRequest{By: session.PauseByOperator, Kind: session.PauseTakeover, Reason: reason})
	if err != nil {
		return session.PauseInfo{}, err
	}
	if rt := s.runtimeOf(ss.ID()); rt != nil {
		if b := rt.current(); b != nil {
			if err := b.raiseWindow(ctx); err != nil {
				s.log.Warn("the session's window could not be brought to the front", "session", ss.Name(), "code", action.CodeOf(err))
				return info, action.Wrap(err, session.CodeNotFound, "the session is paused, but its window could not be brought to the front",
					"Switch to the browser window yourself; hand it back with `reya-browser session handback` when done.")
			}
		}
	}
	return info, nil
}

// Handback ends the operator's pause of a session (a takeover or any other pause the operator
// may end), so the agent can carry on.
func (s *Service) Handback(ctx context.Context, c session.Caller, ref string) (session.PauseInfo, error) {
	return s.mgr.Resume(ctx, c, ref)
}

// CheckProfile tells whether a profile is probably signed in to a site, from its cookie
// database alone: no browser starts and no cookie value is read. A profile in use is refused.
func (s *Service) CheckProfile(ctx context.Context, name, site string, cookies []string) (hitl.CheckResult, error) {
	return hitl.CheckProfile(ctx, s.profiles, hitl.CheckOptions{Profile: name, Site: site, Cookies: cookies})
}
