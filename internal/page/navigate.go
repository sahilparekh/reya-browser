package page

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// NavigateOptions are the parameters of Navigate.
type NavigateOptions struct {
	Common
	// URL to load. Without a scheme, https:// is assumed.
	URL string
	// Force navigates even when earlier attempts kept redirecting away.
	Force bool
}

const (
	defaultNavTimeout = 30 * time.Second
	// redirectLimit is how many navigations to the same page may land
	// somewhere else before REDIRECT_LOOP.
	redirectLimit = 3
)

// redirectRec counts navigations to one page that landed on another.
type redirectRec struct {
	landed string
	count  int
}

// Navigate loads a URL in the tab and waits until its document is ready.
func (p *Page) Navigate(ctx context.Context, o NavigateOptions) *action.Result {
	if o.Settle == "" {
		o.Settle = "navigation"
	}
	u, err := normalizeURLOpt(o.URL, p.o.AllowFileURLs)
	if err != nil {
		return p.finish(action.Fail("navigate", err), time.Now())
	}
	key := pageKey(u)
	if !o.Force {
		p.mu.Lock()
		rec := p.redirects[key]
		p.mu.Unlock()
		if rec != nil && rec.count >= redirectLimit {
			return p.finish(action.Fail("navigate", action.RedirectLoop(u, rec.count, rec.landed)), time.Now())
		}
	}
	timeout := o.timeout(defaultNavTimeout)
	nl := &navLimit{deadline: time.Now().Add(timeout), timeout: timeout, url: u}
	defer p.navigating(ctx)()
	r := p.job(context.WithValue(ctx, navLimitKey{}, nl), "navigate", o.Common, func(ctx context.Context, r *action.Result) error {
		return p.navigate(ctx, r, u, nl)
	})
	if r.OK && r.URL != "" {
		landed := pageKey(r.URL)
		p.mu.Lock()
		if landed == key || strings.HasPrefix(u, "about:") || strings.HasPrefix(u, "data:") {
			delete(p.redirects, key)
		} else {
			rec := p.redirects[key]
			if rec == nil || rec.landed != landed {
				rec = &redirectRec{landed: landed}
				p.redirects[key] = rec
			}
			rec.count++
			if rec.count >= 2 {
				r.AddNotice("redirected", "the page sent the browser to "+r.URL+" instead of "+u, map[string]any{"count": rec.count})
			} else {
				r.AddNotice("redirected", "landed on "+r.URL, nil)
			}
		}
		p.mu.Unlock()
	}
	return r
}

// Retries of a navigation the browser aborted itself (see retryNavError).
const (
	navRetries    = 2
	navRetryDelay = 200 * time.Millisecond
)

// retryNavError reports whether a main-frame navigation that failed with errText may be sent
// again unchanged. Only net::ERR_CERT_VERIFIER_CHANGED qualifies: the browser raises it on
// requests still waiting for a connection when its certificate verifier is reconfigured (it
// does so once on its own shortly after start-up), so the request never got a response and
// nothing reached the page. Only a GET is ever retried; a navigation carrying a body, such as
// a form POST, never is.
func retryNavError(method, errText string) bool {
	return method == "GET" && strings.Contains(errText, "ERR_CERT_VERIFIER_CHANGED")
}

func (p *Page) navigate(ctx context.Context, r *action.Result, u string, nl *navLimit) error {
	timeout := nl.timeout
	nctx, cancel := context.WithDeadline(ctx, nl.deadline)
	defer cancel()
	var res page.NavigateResult
	for attempt := 0; ; attempt++ {
		var err error
		// Page.navigate always loads the URL with a GET.
		res, err = cdproto.Call(nctx, p.s, page.Navigate, page.NavigateParams{URL: u})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				_, _ = cdproto.Call(sctx, p.s, page.StopLoading, cdproto.Empty{})
				scancel()
				return action.NavigationTimeout(u, timeout.Seconds())
			}
			return err
		}
		if attempt >= navRetries || !retryNavError("GET", res.ErrorText) || time.Until(nl.deadline) <= navRetryDelay {
			break
		}
		p.log.Debug("navigation aborted by the browser; retrying", "error", res.ErrorText, "attempt", attempt+1)
		t := time.NewTimer(navRetryDelay)
		select {
		case <-t.C:
		case <-nctx.Done():
			t.Stop()
			return nctx.Err()
		}
	}
	if res.ErrorText != "" {
		if strings.Contains(res.ErrorText, "TOO_MANY_REDIRECTS") {
			return action.RedirectLoop(u, 20, "")
		}
		return action.NavigationFailed(u, res.ErrorText)
	}
	if res.IsDownload {
		r.AddNotice("download", "the URL started a download instead of loading a page", map[string]any{"url": u})
	}
	return nil
}

// navigating tells Options.Navigating that a call is about to load something into the tab.
func (p *Page) navigating(ctx context.Context) (done func()) {
	if p.o.Navigating == nil {
		return func() {}
	}
	if done = p.o.Navigating(ctx); done == nil {
		return func() {}
	}
	return done
}

// Back goes back one entry in the tab's history.
func (p *Page) Back(ctx context.Context, c Common) *action.Result {
	return p.history(ctx, "back", -1, c)
}

// Forward goes forward one entry in the tab's history.
func (p *Page) Forward(ctx context.Context, c Common) *action.Result {
	return p.history(ctx, "forward", 1, c)
}

func (p *Page) history(ctx context.Context, tool string, delta int, c Common) *action.Result {
	if c.Settle == "" {
		c.Settle = "navigation"
	}
	timeout := c.timeout(defaultNavTimeout)
	ctx = context.WithValue(ctx, navLimitKey{}, &navLimit{deadline: time.Now().Add(timeout), timeout: timeout, url: tool})
	defer p.navigating(ctx)()
	return p.job(ctx, tool, c, func(ctx context.Context, r *action.Result) error {
		h, err := cdproto.Call(ctx, p.s, page.GetNavigationHistory, cdproto.Empty{})
		if err != nil {
			return err
		}
		i := int(h.CurrentIndex) + delta
		if i < 0 || i >= len(h.Entries) {
			return action.NoHistory(tool)
		}
		_, err = cdproto.Call(ctx, p.s, page.NavigateToHistoryEntry, page.NavigateToHistoryEntryParams{EntryID: h.Entries[i].ID})
		return err
	})
}

// Reload reloads the tab.
func (p *Page) Reload(ctx context.Context, c Common) *action.Result {
	if c.Settle == "" {
		c.Settle = "navigation"
	}
	timeout := c.timeout(defaultNavTimeout)
	ctx = context.WithValue(ctx, navLimitKey{}, &navLimit{deadline: time.Now().Add(timeout), timeout: timeout, url: "reload"})
	defer p.navigating(ctx)()
	return p.job(ctx, "reload", c, func(ctx context.Context, r *action.Result) error {
		_, err := cdproto.Call(ctx, p.s, page.Reload, page.ReloadParams{})
		return err
	})
}

// NormalizeURL returns the address navigation loads for raw (https:// added when it has no
// scheme), or raw itself when navigation would refuse it. Pacing and wall checks use it so they
// see the site the browser is sent to.
func NormalizeURL(raw string) string {
	if u, err := normalizeURLOpt(raw, true); err == nil {
		return u
	}
	return raw
}

// normalizeURL adds https:// to a URL without a scheme and refuses schemes
// an agent should not load: only http, https, about:blank and data: URLs
// pass. file: URLs need Options.AllowFileURLs (normalizeURLOpt). A text
// directive in the fragment ("#:~:text=…") is left out: it would make the
// browser look for that text in the page, in what its fields hold too, and
// show where it is (targets.StripTextDirective).
func normalizeURL(raw string) (string, error) { return normalizeURLOpt(raw, false) }

func normalizeURLOpt(raw string, allowFile bool) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", action.InvalidArgs("navigate", "url", "is empty", "a URL such as https://example.com")
	}
	low := strings.ToLower(u)
	switch {
	case low == "about:blank":
		return "about:blank", nil
	case strings.HasPrefix(low, "about:"):
		return "", action.InvalidArgs("navigate", "url", "is an about: page other than about:blank", "an http or https URL")
	case strings.HasPrefix(low, "data:"):
		return u, nil
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	pu, err := url.Parse(u)
	if err != nil {
		return "", action.InvalidArgs("navigate", "url", "is not a valid URL", "a URL such as https://example.com")
	}
	switch strings.ToLower(pu.Scheme) {
	case "http", "https":
		if pu.Host == "" {
			return "", action.InvalidArgs("navigate", "url", "is not a valid URL", "a URL such as https://example.com")
		}
	case "file":
		if !allowFile {
			return "", action.InvalidArgs("navigate", "url", "is a local file URL, which this session does not allow",
				"an http or https URL (local files need the session's file access option)")
		}
	default:
		return "", action.InvalidArgs("navigate", "url", "has the unsupported scheme "+pu.Scheme, "an http or https URL")
	}
	return targets.StripTextDirective(u), nil
}

// pageKey identifies a page for redirect tracking: scheme, host and path.
func pageKey(raw string) string {
	pu, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	path := strings.TrimSuffix(pu.Path, "/")
	return strings.ToLower(pu.Scheme+"://"+pu.Host) + path
}
