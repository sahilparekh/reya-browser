package detect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// DefaultWindowOpens is how many tabs, and how many same-site popups, the
// window-geometry phase opens when Options.WindowOpens is zero. A window
// without bounds at load was intermittent (about half of new tabs before
// the launch fix), so twenty clean opens in a row make a regression very
// unlikely to slip through.
const DefaultWindowOpens = 20

// crossSiteOpens is how many cross-site popups the phase opens. They are
// reported, never failed on: see environment.window-size-cross-site-popup.
const crossSiteOpens = 5

// backgroundOpens is how many tabs the phase opens behind the active one,
// and how many it opens a person's way (a modifier click on a link) to
// compare with.
const backgroundOpens = 3

// winSample is what one window reported about its geometry:
// [outerWidth, outerHeight, screenX, screenY, innerWidth, innerHeight] at
// its document's first script and a moment later.
type winSample struct {
	via   string
	First []int `json:"first"`
	Later []int `json:"later"`
}

// zeroOuter reports whether g has no outer size.
func zeroOuter(g []int) bool { return len(g) != 6 || g[0] <= 0 || g[1] <= 0 }

// windowPhase is what the window-geometry phase saw.
type windowPhase struct {
	ran bool
	// windows: the session's window and the popups opened on its site.
	windows []winSample
	errs    []string
	// newTabs: tabs opened in the session's window the way a session
	// opens the tab it then works in.
	newTabs []winSample
	tabErrs []string
	// crossSite: window.open of a page on another site.
	crossSite []winSample
	crossErrs []string
	// background: tabs opened behind the active one as a session's
	// background open does; userBackground: the same opened by a modifier
	// click on a link, Chrome's own background tab.
	background     []winSample
	userBackground []winSample
	bgErrs         []string
}

func winURL(host, query string) string {
	return "https://" + host + "/probe/win.html?" + query
}

// sessionTab is how a session opens a tab it then works in (package tabs,
// Tracker.Open): a headless browser keeps to the window it has and leaves
// the focus to the browser; a visible one is never raised, so the tab is
// opened without focus, which gives it a window of its own (the session's
// first tab makes the session's window).
func (h *Harness) sessionTab(first bool) targets.OpenOptions {
	if h.opts.Headless {
		return targets.OpenOptions{}
	}
	no := false
	return targets.OpenOptions{Focus: &no, NewWindow: first}
}

// observeWindows mirrors how a session's tabs and a page's popups come to
// be, and reads the geometry each new window saw at its first script: the
// session's window, n tabs opened in it, n same-site and a few cross-site
// popups from it, and a few tabs opened behind it, both as a session does
// and as a person does.
func (h *Harness) observeWindows(ctx context.Context, n int) *windowPhase {
	w := &windowPhase{ran: true}
	home, err := h.m.Open(ctx, winURL(ProbeHost, "via=window&other=https://"+OtherHost), h.sessionTab(true))
	if err != nil {
		w.errs = append(w.errs, fmt.Sprintf("the session window: %v", err))
		return w
	}
	defer h.closeTab(home.ID())
	s := home.Session()
	first, err := h.readWin(ctx, s)
	if err != nil {
		w.errs = append(w.errs, fmt.Sprintf("the session window: %v", err))
		return w
	}
	first.via = "session window"
	w.windows = append(w.windows, first)

	for i := range n {
		got, err := h.openWindowTab(ctx, winURL(ProbeHost, fmt.Sprintf("via=tab&n=%d", i)), h.sessionTab(false), "tab")
		if err != nil {
			w.tabErrs = append(w.tabErrs, fmt.Sprintf("tab %d: %v", i, err))
			continue
		}
		w.newTabs = append(w.newTabs, got)
	}

	// Plain clicks: the phase measures windows, not input, and dozens of
	// humanized clicks would only make it slow.
	cctx := input.WithCallOptions(ctx, input.CallOptions{Mode: input.ModeOff})
	for i := range n + crossSiteOpens {
		cross := i >= n
		btn, query := "open", fmt.Sprintf("via=open&n=%d", i)
		if cross {
			btn, query = "open-x", fmt.Sprintf("via=xopen&n=%d", i)
		}
		got, err := h.openFromPage(cctx, s, btn, 0, query)
		switch {
		case err != nil && cross:
			w.crossErrs = append(w.crossErrs, fmt.Sprintf("cross-site popup %d: %v", i-n, err))
		case err != nil:
			w.errs = append(w.errs, fmt.Sprintf("same-site popup %d: %v", i, err))
		case cross:
			got.via = "cross-site popup"
			w.crossSite = append(w.crossSite, got)
		default:
			got.via = "same-site popup"
			w.windows = append(w.windows, got)
		}
	}

	mods := input.ModCtrl
	if runtime.GOOS == "darwin" {
		mods = input.ModMeta
	}
	no := false
	for i := range backgroundOpens {
		if err := h.front(ctx, s); err != nil {
			w.bgErrs = append(w.bgErrs, fmt.Sprintf("background tab %d: %v", i, err))
			break
		}
		got, err := h.openWindowTab(ctx, winURL(ProbeHost, fmt.Sprintf("via=bg&n=%d", i)),
			targets.OpenOptions{Focus: &no, Inactive: true}, "background tab")
		if err != nil {
			w.bgErrs = append(w.bgErrs, fmt.Sprintf("background tab %d: %v", i, err))
		} else {
			w.background = append(w.background, got)
		}
		got, err = h.openFromPage(cctx, s, "link", mods, "via=link")
		if err != nil {
			w.bgErrs = append(w.bgErrs, fmt.Sprintf("modifier-clicked link %d: %v", i, err))
			continue
		}
		got.via = "modifier-clicked link"
		w.userBackground = append(w.userBackground, got)
	}
	return w
}

func (h *Harness) openWindowTab(ctx context.Context, url string, oo targets.OpenOptions, via string) (winSample, error) {
	tg, err := h.m.Open(ctx, url, oo)
	if err != nil {
		return winSample{}, err
	}
	defer h.closeTab(tg.ID())
	got, err := h.readWin(ctx, tg.Session())
	got.via = via
	return got, err
}

// openFromPage clicks element id on the session window's page (with
// modifiers) and reads the new tab whose URL ends in query.
func (h *Harness) openFromPage(ctx context.Context, s *cdp.Session, id string, mods input.Mods, query string) (winSample, error) {
	if err := h.front(ctx, s); err != nil {
		return winSample{}, err
	}
	t, err := h.target(ctx, s, id)
	if err != nil {
		return winSample{}, err
	}
	if err := h.human.Click(ctx, s, t, input.ClickOpts{Button: input.Left, Count: 1, Mods: mods}); err != nil {
		return winSample{}, fmt.Errorf("clicking #%s: %w", id, err)
	}
	wctx, cancel := context.WithTimeout(ctx, pageTimeout)
	defer cancel()
	info, err := h.m.WaitFor(wctx, func(i targets.Info) bool {
		return i.Type == "page" && i.Attached && strings.HasSuffix(i.URL, "/probe/win.html?"+query)
	})
	if err != nil {
		return winSample{}, fmt.Errorf("the new tab did not appear: %w", err)
	}
	defer h.closeTab(info.TargetID)
	tg := h.m.Target(info.TargetID)
	if tg == nil {
		return winSample{}, errors.New("the new tab closed")
	}
	select {
	case <-tg.Ready():
	case <-wctx.Done():
		return winSample{}, wctx.Err()
	}
	return h.readWin(ctx, tg.Session())
}

func (h *Harness) readWin(ctx context.Context, s *cdp.Session) (winSample, error) {
	var got winSample
	err := h.readJSON(ctx, s, "result", func(raw string) bool {
		return json.Unmarshal([]byte(raw), &got) == nil && len(got.First) == 6 && len(got.Later) == 6
	})
	return got, err
}

// zeroSamples describes the samples whose window had no outer size at
// first or later.
func zeroSamples(ss []winSample) (first, later []string) {
	for i, s := range ss {
		if zeroOuter(s.First) {
			first = append(first, fmt.Sprintf("%s %d %v", s.via, i, s.First))
		}
		if zeroOuter(s.Later) {
			later = append(later, fmt.Sprintf("%s %d %v", s.via, i, s.Later))
		}
	}
	return first, later
}

// sizeProblems are the samples' windows without an outer size, at first
// or later.
func sizeProblems(what string, ss []winSample) []string {
	var p []string
	zf, zl := zeroSamples(ss)
	if len(zf) > 0 {
		p = append(p, fmt.Sprintf("%d of %d %s had no outer size at their first script: %s", len(zf), len(ss), what, strings.Join(zf, ", ")))
	}
	if len(zl) > 0 {
		p = append(p, fmt.Sprintf("%d of %d %s still had no outer size later: %s", len(zl), len(ss), what, strings.Join(zl, ", ")))
	}
	return p
}

// windowChecks judge the window-geometry phase. It returns the problems
// and evidence of the session window and same-site popups, which
// environment.window-size adds to the probe page's own, and records the
// phase's other checks.
func windowChecks(c *checker, w *windowPhase) (problems []string, evidence string) {
	problems = append(append(problems, w.errs...), sizeProblems("new windows", w.windows)...)
	zf, _ := zeroSamples(w.windows)
	evidence = fmt.Sprintf("%d new windows (the session window and same-site popups), %d without outer size at first script", len(w.windows), len(zf))

	tf, _ := zeroSamples(w.newTabs)
	c.add("environment", "environment.window-size-new-tab", append(append([]string(nil), w.tabErrs...), sizeProblems("new tabs", w.newTabs)...),
		fmt.Sprintf("%d tabs opened as a session opens them, %d without outer size at first script", len(w.newTabs), len(tf)))

	xf, xl := zeroSamples(w.crossSite)
	xev := fmt.Sprintf("%d cross-site popups opened, %d without outer size at first script", len(w.crossSite), len(xf))
	var xp []string
	xp = append(xp, w.crossErrs...)
	if len(xl) > 0 {
		xp = append(xp, "a cross-site popup still had no outer size later: "+strings.Join(xl, ", "))
	}
	switch {
	case len(xp) > 0:
		c.set("environment", "environment.window-size-cross-site-popup", Fail, xev, strings.Join(xp, "; "))
	case len(xf) > 0:
		c.set("environment", "environment.window-size-cross-site-popup", Known, xev+": "+strings.Join(xf, ", "), crossSiteLimitation)
	default:
		c.set("environment", "environment.window-size-cross-site-popup", Pass, xev, "")
	}

	// A background tab must look like one a person opened. Chrome itself
	// gives a tab loaded behind the active one no outer size until it is
	// shown, so the comparison, not the size, is the check.
	var bp []string
	bp = append(bp, w.bgErrs...)
	bev := fmt.Sprintf("%d tabs opened behind the active one as a session does, %d by a modifier click", len(w.background), len(w.userBackground))
	if len(w.userBackground) == 0 {
		bp = append(bp, "no tab was opened by a modifier click to compare with")
	} else {
		ref := w.userBackground[0]
		bev += fmt.Sprintf("; a person's background tab reads %v at load", ref.First)
		for _, s := range append(append([]winSample(nil), w.userBackground...), w.background...) {
			if zeroOuter(s.First) != zeroOuter(ref.First) || zeroOuter(s.Later) != zeroOuter(ref.Later) {
				bp = append(bp, fmt.Sprintf("%s reads %v then %v, a modifier-clicked link's tab %v then %v", s.via, s.First, s.Later, ref.First, ref.Later))
			}
		}
	}
	c.add("environment", "environment.window-size-background-tab", bp, bev)
	return problems, evidence
}

// crossSiteLimitation is the documented gap the cross-site popup check
// reports instead of failing.
const crossSiteLimitation = "known limitation: a window.open popup on another site starts in a new renderer that can run its first script " +
	"before the window's bounds arrive, reading outerWidth/outerHeight 0; the values are right a moment later"
