package page

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// WaitOptions are the parameters of Wait. Exactly one condition is given.
type WaitOptions struct {
	Common
	// URL waits until the page URL matches: a substring, a glob with *, or
	// a /regexp/ (with an optional i flag).
	URL string
	// Title waits until the title matches, like URL.
	Title string
	// Text waits until the visible text contains this (case-insensitive).
	Text string
	// Gone waits until the visible text no longer contains this.
	Gone string
	// Locator with State waits for an element state: visible (default),
	// hidden, attached, detached, enabled, disabled, checked, unchecked,
	// editable.
	Locator
	State string
	// TimeMS waits a fixed time (at most 30 s).
	TimeMS int
	// Load waits for load (default) or domcontentloaded.
	Load string
	// DOMStable waits until the DOM has not changed for 500 ms.
	DOMStable bool
	// NetworkIdle waits until no request is in flight for 500 ms.
	NetworkIdle bool
}

const (
	defaultWaitTimeout = 10 * time.Second
	maxFixedWait       = 30 * time.Second
	waitPoll           = 100 * time.Millisecond
	stableQuiet        = 500
)

// Wait waits for a condition on the page, re-checking on every page event
// and every 100 ms. It fails with WAIT_TIMEOUT.
func (p *Page) Wait(ctx context.Context, o WaitOptions) *action.Result {
	if o.Settle == "" {
		o.Settle = "none"
	}
	return p.job(ctx, "wait", o.Common, func(ctx context.Context, r *action.Result) error {
		n := 0
		for _, set := range []bool{o.URL != "", o.Title != "", o.Text != "", o.Gone != "", strings.TrimSpace(o.Target) != "",
			o.TimeMS > 0, o.Load != "", o.DOMStable, o.NetworkIdle} {
			if set {
				n++
			}
		}
		if n != 1 {
			return action.InvalidArgs("wait", "condition", fmt.Sprintf("has %d conditions", n),
				"exactly one of url, title, text, gone, target (with state), time_ms, load, dom_stable, network_idle")
		}
		timeout := o.timeout(defaultWaitTimeout)
		start := time.Now()
		deadline := start.Add(timeout)
		done := func(cond string) error {
			r.Set("waited_ms", time.Since(start).Milliseconds())
			r.Set("condition", cond)
			return nil
		}
		switch {
		case o.TimeMS > 0:
			d := time.Duration(o.TimeMS) * time.Millisecond
			if d > maxFixedWait {
				return action.InvalidArgs("wait", "time_ms", "is more than 30000", "a condition to wait for instead of a fixed time")
			}
			sleep(ctx, d)
			return done(fmt.Sprintf("time %d ms", o.TimeMS))
		case o.DOMStable:
			if p.quietFor(ctx, deadline, stableQuiet) {
				return done("dom_stable")
			}
			return p.waitTimeout(ctx, "the DOM to stop changing", timeout)
		case o.NetworkIdle:
			if p.o.Network == nil {
				r.AddNotice("network_idle_unavailable", "network tracking is off; waited for the DOM to stop changing instead", nil)
				if p.quietFor(ctx, deadline, stableQuiet) {
					return done("dom_stable")
				}
				return p.waitTimeout(ctx, "the DOM to stop changing", timeout)
			}
			if p.networkIdle(ctx, deadline, stableQuiet*time.Millisecond) {
				return done("network_idle")
			}
			return p.waitTimeout(ctx, "the network to go idle", timeout)
		}
		cond, check, err := p.waitCondition(o)
		if err != nil {
			return err
		}
		scripted := o.URL == "" && o.Title == ""
		w := p.watch()
		defer w.close()
		for {
			// Each check has the wait's deadline: with a JavaScript dialog
			// open, script calls block until the dialog closes.
			ok := false
			if open, _ := p.dialogOpen(); !open || !scripted {
				cctx, cancel := context.WithDeadline(ctx, deadline.Add(100*time.Millisecond))
				ok, err = check(cctx)
				cancel()
				if err != nil && ctx.Err() == nil && time.Now().After(deadline) {
					err = nil // the check itself ran out of time
				}
				if err != nil && ctx.Err() == nil {
					if open, _ := p.dialogOpen(); open {
						err = nil
					}
				}
				if err != nil {
					return err
				}
			}
			if ok {
				return done(cond)
			}
			if time.Now().After(deadline) {
				return p.waitTimeout(ctx, cond, timeout)
			}
			next := time.Now().Add(waitPoll)
			if next.After(deadline) {
				next = deadline
			}
			w.until(ctx, next, func(watchState) bool { return false })
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	})
}

func (p *Page) waitTimeout(ctx context.Context, cond string, timeout time.Duration) error {
	if open, msg := p.dialogOpen(); open {
		return action.WaitTimeoutDialog(cond, timeout.Milliseconds(), p.Mask(msg))
	}
	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	ns := p.navState(nctx)
	return action.WaitTimeout(cond, timeout.Milliseconds(), p.maskAt(ns.url, ns.url), p.maskAt(ns.url, ns.title))
}

// waitCondition returns a description and a check for a polled condition.
func (p *Page) waitCondition(o WaitOptions) (string, func(context.Context) (bool, error), error) {
	switch {
	case o.URL != "":
		m, err := textMatcher("url", o.URL)
		if err != nil {
			return "", nil, err
		}
		// Matched as the agent is shown it (masked), so that the answer tells nothing about a
		// secret the address may hold that a result does not. The address and the title are
		// judged by the address they were read with (maskAt): the tab may have gone on to
		// another page by the time they are.
		return "url " + o.URL, func(ctx context.Context) (bool, error) {
			ns := p.navState(ctx)
			return m(p.maskAt(ns.url, ns.url)), nil
		}, nil
	case o.Title != "":
		m, err := textMatcher("title", o.Title)
		if err != nil {
			return "", nil, err
		}
		return "title " + o.Title, func(ctx context.Context) (bool, error) {
			ns := p.navState(ctx)
			return m(p.maskAt(ns.url, ns.title)), nil
		}, nil
	case o.Text != "":
		return fmt.Sprintf("text %q", o.Text), func(ctx context.Context) (bool, error) { return p.textPresent(ctx, o.Text) }, nil
	case o.Gone != "":
		return fmt.Sprintf("text %q to disappear", o.Gone), func(ctx context.Context) (bool, error) {
			ok, err := p.textPresent(ctx, o.Gone)
			return !ok, err
		}, nil
	case o.Load != "":
		want := strings.ToLower(o.Load)
		if want != "load" && want != "domcontentloaded" {
			return "", nil, action.InvalidArgs("wait", "load", "must be load or domcontentloaded", "load")
		}
		return want, func(ctx context.Context) (bool, error) {
			var st string
			if err := p.o.Worlds.CallValue(ctx, p.s, "", jsReadyState, nil, &st); err != nil {
				return false, nil // between documents
			}
			return st == "complete" || (want == "domcontentloaded" && st == "interactive"), nil
		}, nil
	}
	sp, err := o.spec()
	if err != nil {
		return "", nil, err
	}
	state := strings.ToLower(o.State)
	if state == "" {
		state = "visible"
	}
	switch state {
	case "visible", "hidden", "attached", "detached", "enabled", "disabled", "checked", "unchecked", "editable":
	default:
		return "", nil, action.InvalidArgs("wait", "state", "is not a known state",
			"visible, hidden, attached, detached, enabled, disabled, checked, unchecked or editable")
	}
	return o.Target + " " + state, func(ctx context.Context) (bool, error) { return p.elementState(ctx, sp, state) }, nil
}

// elementState checks one state of a target. A target that is missing is
// hidden and detached; errors that waiting cannot fix are returned.
func (p *Page) elementState(ctx context.Context, sp spec, state string) (bool, error) {
	h, err := p.resolve(ctx, sp)
	gone := false
	if err != nil {
		switch action.CodeOf(err) {
		case action.CodeElementNotFound, action.CodeStaleRef, action.CodeFrameDetached:
			gone = true
		default:
			return false, err
		}
	} else if h.rebound {
		gone = true // the node we waited on was replaced
	}
	switch state {
	case "detached":
		return gone, nil
	case "attached":
		return !gone, nil
	}
	if gone {
		return state == "hidden", nil
	}
	switch state {
	case "visible", "hidden":
		var vis bool
		if err := p.callOn(ctx, h.sess, h.obj, jsVisible, nil, &vis); err != nil {
			return false, err
		}
		return vis == (state == "visible"), nil
	case "enabled", "disabled":
		var st struct {
			Disabled bool `json:"disabled"`
		}
		if err := p.callOn(ctx, h.sess, h.obj, jsEnabled, nil, &st); err != nil {
			return false, err
		}
		return st.Disabled == (state == "disabled"), nil
	case "checked", "unchecked":
		var st string
		if err := p.callOn(ctx, h.sess, h.obj, jsChecked, nil, &st); err != nil {
			return false, err
		}
		return (st == "true") == (state == "checked"), nil
	case "editable":
		var f field
		if err := p.callOn(ctx, h.sess, h.obj, jsField, nil, &f); err != nil {
			return false, err
		}
		var st struct {
			Disabled bool `json:"disabled"`
		}
		if err := p.callOn(ctx, h.sess, h.obj, jsEnabled, nil, &st); err != nil {
			return false, err
		}
		return f.textual() && !f.Readonly && !st.Disabled, nil
	}
	return false, nil
}

// textPresent looks for visible text in the page and its frames. The text is compared as the
// agent is shown it: the page looks first (cheaply, in its own text), and only when it finds the
// text is the page captured as a snapshot captures it, masked the same way (whole values, and
// values split over consecutive text nodes, see hideSplitText), and
// the text looked for there. Masking only hides text, so what the page does not find cannot be
// there masked. A page that shows a stored secret, whole or split one character per box, then
// answers no more about it than its snapshot does.
//
// In a tab under the secret rules (fieldlock.go) the page is not asked first: its own text
// holds what the snapshot hides (what its fields hold, the values masking covers), and how long
// the answer took would tell whether the text looked for is among it. Only the capture is
// looked at there, every time.
func (p *Page) textPresent(ctx context.Context, needle string) (bool, error) {
	want := foldText(needle)
	if want == "" {
		return true, nil
	}
	found := p.UnderSecretRules(ctx)
	for _, s := range p.sessions() {
		if found {
			break
		}
		var ok bool
		err := p.o.Worlds.CallValue(ctx, s, "", jsTextPresent, []any{needle}, &ok)
		if err != nil {
			if s == p.s {
				return false, nil // between documents; check again
			}
			continue
		}
		found = ok
	}
	if !found {
		return false, nil
	}
	t, err := p.capture(ctx)
	if err != nil {
		return false, nil // check again
	}
	return shownTextContains(t, want), nil
}

// textMatcher builds a matcher from a substring, a glob with *, or a
// /regexp/ with an optional i flag.
func textMatcher(field, pat string) (func(string) bool, error) {
	if len(pat) >= 2 && pat[0] == '/' {
		end := strings.LastIndexByte(pat, '/')
		if end > 0 {
			flags := pat[end+1:]
			if flags == "" || flags == "i" {
				expr := pat[1:end]
				if flags == "i" {
					expr = "(?i)" + expr
				}
				re, err := regexp.Compile(expr)
				if err != nil {
					return nil, action.InvalidArgs("wait", field, "is not a valid regular expression: "+err.Error(), "/checkout/ or a plain substring")
				}
				return re.MatchString, nil
			}
		}
	}
	if strings.Contains(pat, "*") {
		parts := strings.Split(pat, "*")
		for i, s := range parts {
			parts[i] = regexp.QuoteMeta(s)
		}
		re, err := regexp.Compile("^" + strings.Join(parts, ".*") + "$")
		if err != nil {
			return nil, action.InvalidArgs("wait", field, "is not a valid pattern: "+err.Error(), "a glob such as */checkout or a plain substring")
		}
		return re.MatchString, nil
	}
	return func(s string) bool { return strings.Contains(s, pat) }, nil
}

// ObserveOptions are the parameters of Observe. Common.Observe picks diff
// (the default: what changed since the last observation the agent saw) or
// full; MaxTokens bounds it. Settle and TimeoutMS are not used.
type ObserveOptions struct {
	Common
}

// Observe returns the page as it is now, without acting on it or waiting
// for it: a diff against the last observation, or a full snapshot after a
// navigation (or when asked). While a JavaScript dialog is open it returns
// no snapshot, with a notice, since the page cannot be read until the
// dialog is answered.
func (p *Page) Observe(ctx context.Context, o ObserveOptions) *action.Result {
	c := o.Common
	c.Settle = "none"
	if strings.EqualFold(c.Observe, "none") {
		c.Observe = "diff"
	}
	return p.job(ctx, "observe", c, func(ctx context.Context, r *action.Result) error {
		if open, msg := p.dialogOpen(); open {
			r.AddNotice("dialog.opened", "a JavaScript dialog is open: "+p.clip(msg, 120), nil)
		}
		return nil
	})
}
