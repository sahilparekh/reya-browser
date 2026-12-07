package agent

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/network"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// defaultWait is the wait tool's default timeout.
const defaultWait = 30 * time.Second

func (a *Agent) wait(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.WaitParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	if p.For == "human" {
		return a.fail(ctx, c, notImplemented("waiting for a human hand-back",
			"ask the user in chat to finish in the browser window and tell you; then call snapshot"))
	}
	return a.run(ctx, c, p.Session, session.Read, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.waitCore(ctx, c, b, p, false)
	})
}

func (a *Agent) waitCore(ctx context.Context, c *tools.Call, b *runtime.Browser, p tools.WaitParams, quiet bool) (*tools.Result, error) {
	timeout := defaultWait
	if p.TimeoutMS > 0 {
		timeout = time.Duration(p.TimeoutMS) * time.Millisecond
	}
	stop := progress(c, "waiting for "+p.For, timeout)
	defer stop()
	observe := "diff"
	if quiet {
		observe = "none"
	}
	cm := page.Common{TimeoutMS: int(timeout.Milliseconds()), Observe: observe, MaxTokens: a.maxTokens}
	w := page.WaitOptions{Common: cm}
	v := p.Value
	match := p.Match
	if match == "" {
		match = "contains"
	}
	negated := strings.HasPrefix(match, "not_")
	switch p.For {
	case "url", "title":
		if negated {
			return a.pollTab(ctx, b, p.Tab, p.For, v, match, timeout, cm)
		}
		pat := pagePattern(v, match)
		if p.For == "url" {
			w.URL = pat
		} else {
			w.Title = pat
		}
	case "text":
		switch match {
		case "contains":
			w.Text = v
		case "not_contains":
			w.Gone = v
		default:
			return nil, invalid("text waits compare by contains or not_contains", `use match "contains", or wait for "title"/"url" for exact matches`)
		}
	case "element":
		w.Locator, w.State = page.Locator{Target: v}, "visible"
		if negated {
			w.State = "hidden"
		}
	case "gone":
		if isRef(v) || looksLikeSelector(v) {
			w.Locator, w.State = page.Locator{Target: v}, "hidden"
		} else {
			w.Gone = v
		}
	case "time":
		ms, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), "ms"))
		if err != nil || ms <= 0 {
			return nil, invalid(fmt.Sprintf("time: %q is not a number of milliseconds", v), `pass "value": "500"`)
		}
		if ms > 30000 {
			return nil, invalid("time waits are at most 30000 ms", "wait for a condition (text, url, element, request) instead")
		}
		w.TimeMS = ms
	case "network_idle":
		w.NetworkIdle = true
	case "request":
		return a.waitRequest(ctx, b, v, timeout)
	case "download":
		return a.waitDownload(ctx, b, v, timeout)
	case "popup":
		return a.waitPopup(ctx, b, timeout, cm)
	default:
		return nil, invalid(fmt.Sprintf("cannot wait for %q", p.For), "use url, title, text, element, gone, request, network_idle, download, popup or time")
	}
	pg, tab, err := b.Page(p.Tab)
	if err != nil {
		return nil, err
	}
	r := fromAction(pg.Wait(ctx, w))
	r.Tab = tab
	if r.Snapshot != nil {
		b.SetRefTab(tab)
	}
	return r, nil
}

// pagePattern turns a value and a comparison into the page engine's URL/title pattern.
func pagePattern(v, match string) string {
	switch match {
	case "equals":
		return "/^" + regexp.QuoteMeta(v) + "$/"
	case "glob":
		return v
	case "regex":
		if len(v) > 1 && strings.HasPrefix(v, "/") && (strings.HasSuffix(v, "/") || strings.HasSuffix(v, "/i")) {
			return v
		}
		return "/" + v + "/"
	}
	return "/" + regexp.QuoteMeta(v) + "/"
}

// matcher returns a Go predicate for a comparison.
func matcher(v, match string) (func(string) bool, error) {
	switch strings.TrimPrefix(match, "not_") {
	case "equals":
		return func(s string) bool { return s == v }, nil
	case "glob":
		re, err := regexp.Compile("^" + strings.ReplaceAll(regexp.QuoteMeta(v), `\*`, ".*") + "$")
		if err != nil {
			return nil, err
		}
		return re.MatchString, nil
	case "regex":
		expr := v
		if len(v) > 1 && strings.HasPrefix(v, "/") {
			switch {
			case strings.HasSuffix(v, "/i") && len(v) > 2:
				expr = "(?i)" + v[1:len(v)-2]
			case strings.HasSuffix(v, "/"):
				expr = v[1 : len(v)-1]
			}
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, invalid("value is not a valid regular expression", "fix the pattern, or use match contains")
		}
		return re.MatchString, nil
	}
	return func(s string) bool { return strings.Contains(s, v) }, nil
}

// pollTab waits until a tab's URL or title stops matching.
func (a *Agent) pollTab(ctx context.Context, b *runtime.Browser, tab, what, v, match string, timeout time.Duration, cm page.Common) (*tools.Result, error) {
	m, err := matcher(v, match)
	if err != nil {
		return nil, err
	}
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		info, err := b.Tabs.Tab(tab)
		if err != nil {
			return nil, err
		}
		// Compared as the agent is shown them (masked, and judged by the tab they come from),
		// like the page engine's waits: a pattern that looks for a label finds none in a tab no
		// secret reached.
		// The title is judged by the address the browser told it with, which for a moment
		// after a page arrives is not the one the tab is listed with.
		titled := cmp.Or(info.TitleAt, info.URL)
		got := b.ShownAt(tab, info.URL, info.URL)
		if what == "title" {
			got = b.ShownAt(tab, titled, info.Title)
		}
		if !m(got) {
			r := &tools.Result{OK: true, Tab: tab, URL: info.URL, Title: info.Title, Data: map[string]any{"condition": what + " " + match + " " + v}}
			if cm.Observe != "none" {
				a.observeInto(ctx, b, r, tab, cm.Observe, cm.MaxTokens)
			}
			return r, nil
		}
		if time.Now().After(deadline) {
			return nil, action.WaitTimeout(what+" "+match+" "+v, timeout.Milliseconds(), b.ShownAt(tab, info.URL, info.URL), b.ShownAt(tab, titled, info.Title))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

// looksLikeSelector reports whether v reads as a CSS selector rather than text.
func looksLikeSelector(v string) bool {
	v = strings.TrimSpace(v)
	return strings.HasPrefix(v, "#") || strings.HasPrefix(v, ".") || strings.HasPrefix(v, "[") ||
		strings.HasPrefix(v, "css=") || strings.HasPrefix(v, "xpath=")
}

// waitRequest waits until a request whose URL matches v has finished.
func (a *Agent) waitRequest(ctx context.Context, b *runtime.Browser, v string, timeout time.Duration) (*tools.Result, error) {
	rec := b.Session().Recorder
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	q := network.Query{Scope: network.ScopeSession, Tab: "all", URL: v, Type: "all", Limit: 20,
		After: "n" + strconv.FormatUint(rec.Head(), 10)}
	for {
		f, err := network.ParseQuery(q, time.Now())
		if err != nil {
			return nil, err
		}
		res, err := rec.Wait(wctx, f)
		if err != nil {
			return nil, err
		}
		for _, e := range res.Entries {
			if e.State != network.StatePending {
				return &tools.Result{OK: true, Tab: e.Tab, Data: map[string]any{"request": e},
					Text: network.RenderList(network.ListResult{Entries: []network.Summary{e}, Total: 1, Cursor: res.Cursor}, 300)}, nil
			}
		}
		if wctx.Err() != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, action.New(tools.CodeTimeout, fmt.Sprintf("no request matching %q finished within %d ms", v, timeout.Milliseconds()),
				`Check the pattern with network(action="list"), or raise timeout_ms.`)
		}
		if res.Cursor != "" {
			q.After = res.Cursor
		}
	}
}

// waitDownload waits until a download (or the newest one) finishes.
func (a *Agent) waitDownload(ctx context.Context, b *runtime.Browser, id string, timeout time.Duration) (*tools.Result, error) {
	ds, err := b.Tabs.WaitDownloads(ctx, id, timeout)
	if err != nil {
		return nil, err
	}
	r := &tools.Result{OK: true, Data: map[string]any{"downloads": ds}}
	for _, d := range ds {
		if d.Path != "" && d.State == "completed" {
			r.Artifacts = append(r.Artifacts, tools.Artifact{Kind: "download", ID: d.ID, Path: d.Path, Bytes: d.Bytes})
		}
	}
	return r, nil
}

// waitPopup waits until a tab opens, then observes it if the agent was moved there.
func (a *Agent) waitPopup(ctx context.Context, b *runtime.Browser, timeout time.Duration, cm page.Common) (*tools.Result, error) {
	known := map[string]bool{}
	for _, t := range b.Tabs.List().Tabs {
		known[t.ID] = true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		ch := b.Tabs.Changed()
		ls := b.Tabs.List()
		for _, t := range ls.Tabs {
			if known[t.ID] {
				continue
			}
			r := &tools.Result{OK: true, Changed: true, Data: map[string]any{"tab": t, "active": ls.Active}}
			if cm.Observe != "none" && ls.Active == t.ID {
				a.observeInto(ctx, b, r, t.ID, "diff", cm.MaxTokens)
			}
			return r, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, action.New(tools.CodeTimeout, fmt.Sprintf("no tab opened within %d ms", timeout.Milliseconds()),
				`Check tabs(action="list"); the page may have navigated in place instead.`)
		case <-ch:
		}
	}
}
