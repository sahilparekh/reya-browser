package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/hitl"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// defaultHumanWait is how long human wait and login block unless told otherwise.
const defaultHumanWait = 5 * time.Minute

// loginPoll is how often a login looks at the tabs and cookies.
const loginPoll = 500 * time.Millisecond

func (a *Agent) human(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.HumanParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	caller := CallerOf(ctx, c)
	ref := p.Session
	if ref == "" {
		ref = c.Session
	}
	timeout := defaultHumanWait
	if p.TimeoutMS > 0 {
		timeout = time.Duration(p.TimeoutMS) * time.Millisecond
	}
	mgr := a.svc.Manager()
	switch p.Action {
	case "pause":
		info, created, err := mgr.Pause(ctx, caller, ref, session.PauseRequest{By: session.PauseByAgent, Reason: p.Reason})
		if err != nil {
			return a.fail(ctx, c, err)
		}
		a.svc.Wrote(info.Reason) // the reason is the agent's to write, and lists repeat it
		name := a.sessionName(ctx, caller, ref)
		text := fmt.Sprintf("Session %q is paused for a person (%s). Driving calls are refused until it is resumed; reads still work. "+
			`Call human(action="wait") to block until they hand it back, or human(action="resume") when you no longer need them.`, name, info.ID)
		if !created {
			text = fmt.Sprintf("Session %q was paused already (%s, by %s); you wait for that pause like everyone else.", name, info.ID, info.By)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Session: name, Changed: created, Text: text,
			Data: map[string]any{"paused": info, "created": created}}, nil, nil)
	case "status":
		info, sn, err := mgr.Get(ctx, caller, ref)
		if err != nil {
			return a.finish(ctx, c, nil, sn, err)
		}
		r := &tools.Result{OK: true, Session: info.Name, Data: map[string]any{"paused": false}, Text: fmt.Sprintf("Session %q is not paused.", info.Name)}
		if info.Paused != nil {
			r.Data = map[string]any{"paused": info.Paused}
			r.Text = fmt.Sprintf("Session %q is paused by %s for %ds (%s)", info.Name, info.Paused.By, info.Paused.AgeS, info.Paused.Kind)
			if info.Paused.Reason != "" {
				r.Text += ": " + info.Paused.Reason
			}
			switch info.Paused.Person {
			case session.PersonInControl:
				r.Text += ". A person is in control of it in the dashboard's live view; only the operator resumes it."
			case session.PersonAway:
				r.Text += ". A person took it over in the dashboard's live view and nobody is in control now; only the operator resumes it."
			}
		}
		return a.finish(ctx, c, r, sn, nil)
	case "resume", "cancel":
		end := mgr.Resume
		if p.Action == "cancel" {
			end = mgr.Cancel
		}
		if s := mgr.Lookup(a.sessionName(ctx, caller, ref)); s != nil {
			if li, ok := s.LoginPause(caller); ok {
				end = func(ctx context.Context, caller session.Caller, _ string) (session.PauseInfo, error) {
					return a.endLogin(ctx, caller, s, li, p.Action == "cancel")
				}
			}
		}
		info, err := end(ctx, caller, ref)
		if err != nil {
			return a.fail(ctx, c, err)
		}
		name := a.sessionName(ctx, caller, ref)
		text := fmt.Sprintf("Session %q is resumed after %ds; take a fresh snapshot before acting.", name, info.AgeS)
		if p.Action == "cancel" {
			text = fmt.Sprintf("The pause of session %q is cancelled after %ds (the person is told you gave up); take a fresh snapshot before acting.", name, info.AgeS)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Session: name, Changed: true, Data: map[string]any{"resumed": info, "cancelled": p.Action == "cancel"},
			Text: text}, nil, nil)
	case "wait":
		return a.waitHuman(ctx, c, caller, ref, p.Reason, timeout)
	case "login":
		var pre []session.Notice
		name, sn, _, err := a.ensureSession(ctx, c, ref, "", nil)
		if err != nil {
			return a.finish(ctx, c, nil, sn, err)
		}
		ref, pre = name, sn
		stop := progress(c, "waiting for the sign-in", timeout)
		res, err := a.Login(ctx, caller, LoginOptions{Session: ref, URL: p.URL, Until: p.Until, Reason: p.Reason, Timeout: timeout})
		stop()
		if err != nil {
			r := tools.ErrorResult(err)
			r.Session = res.Session
			return a.finish(ctx, c, r, pre, nil)
		}
		text := fmt.Sprintf("Signed in: %s after %ds. Take a fresh snapshot before acting.", res.Matched, res.WaitedS)
		if res.Already {
			text = fmt.Sprintf("Already signed in: %s held as soon as the page opened.", res.Matched)
		}
		return a.finish(ctx, c, &tools.Result{OK: true, Session: res.Session, URL: res.URL, Changed: true, Text: text,
			Data: map[string]any{"signed_in": true, "matched": res.Matched, "already": res.Already, "waited_s": res.WaitedS}}, pre, nil)
	}
	return a.fail(ctx, c, invalid(fmt.Sprintf("unknown action %q", p.Action), "use pause, wait, resume, status, cancel or login"))
}

// sessionName names the session a call worked on, for messages.
func (a *Agent) sessionName(ctx context.Context, caller session.Caller, ref string) string {
	if s := a.svc.Manager().Lookup(ref); s != nil {
		return s.Name()
	}
	if info, _, err := a.svc.Manager().Get(ctx, caller, ref); err == nil {
		return info.Name
	}
	return ref
}

// waitHuman pauses the session if nobody has, then blocks until that pause ends or the time is
// up (HUMAN_TIMEOUT; the pause stays).
func (a *Agent) waitHuman(ctx context.Context, c *tools.Call, caller session.Caller, ref, reason string, timeout time.Duration) (*tools.Result, error) {
	mgr := a.svc.Manager()
	info, _, err := mgr.Pause(ctx, caller, ref, session.PauseRequest{By: session.PauseByAgent, Reason: reason})
	if err != nil {
		return a.fail(ctx, c, err)
	}
	a.svc.Wrote(info.Reason)
	name := a.sessionName(ctx, caller, ref)
	s := mgr.Lookup(name)
	if s == nil {
		return a.fail(ctx, c, action.New(session.CodeNotFound, fmt.Sprintf("session %q is gone", name), "List the sessions."))
	}
	stop := progress(c, "waiting for a person to hand session "+name+" back", timeout)
	defer stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		changed := s.PauseChanged()
		cur, paused := s.Paused()
		if !paused || cur.ID != info.ID {
			r := &tools.Result{OK: true, Session: name, Changed: true, Data: map[string]any{"resumed": true, "pause": info},
				Text: fmt.Sprintf("Session %q was handed back after %s; take a fresh snapshot before acting, the person may have changed the page.",
					name, time.Since(info.Since).Round(time.Second))}
			if paused {
				r.Data = map[string]any{"resumed": true, "pause": info, "paused_again": cur}
				r.Text += fmt.Sprintf(" It was paused again since (%s, by %s).", cur.ID, cur.By)
			}
			return a.finish(ctx, c, r, nil, nil)
		}
		select {
		case <-changed:
		case <-s.Done():
			return a.fail(ctx, c, action.New(session.CodeNotFound, fmt.Sprintf("session %q was closed while it waited for a person", name),
				"Create a new session."))
		case <-timer.C:
			hint := `Call human(action="wait") again to keep waiting.`
			switch {
			case info.By == session.PauseByAgent && info.Owner == caller.Owner:
				hint += ` If you no longer need the person, call human(action="resume").`
			case info.Kind == session.PauseLogin && info.Owner == caller.Owner:
				hint += ` To give up the sign-in, call human(action="cancel").`
			}
			return a.fail(ctx, c, action.New(hitl.CodeHumanTimeout,
				fmt.Sprintf("session %q is still paused for a person after %s; it stays paused", name, timeout.Round(time.Second)), hint))
		case <-ctx.Done():
			return a.fail(ctx, c, ctx.Err())
		}
	}
}

// LoginOptions configure Agent.Login.
type LoginOptions struct {
	// Session is the session to sign in on (the caller's current or default one when empty).
	Session string
	// URL is the sign-in page.
	URL string
	// Until says when the person is done (see hitl.ParseUntil); empty means leaving the page.
	Until string
	// Reason is shown to the person; empty says to sign in.
	Reason string
	// Timeout bounds the wait (defaultHumanWait when 0).
	Timeout time.Duration
	// OnPaused, when set, is told once the session waits for the person.
	OnPaused func(session string, info session.PauseInfo)
}

// LoginResult is what a sign-in ended with. It never holds a cookie value.
type LoginResult struct {
	Session string
	// Matched is the condition that held.
	Matched string
	// URL is the active tab's address at the end, without its query or fragment (they often
	// carry one-time codes), masked.
	URL string
	// Already is set when the condition held as soon as the page opened.
	Already bool
	WaitedS int
}

// Login opens a sign-in page on a session, hands the session to a person, and waits until the
// condition holds or the time is up. The sign-in's pause is the service's, held for the caller,
// and private unless hitl.login_private is off: agents see neither the page nor its events
// while the person types. It ends when the condition holds, by the operator, or when the
// caller gives the sign-in up (human cancel; human resume after LOGIN_TIMEOUT), which first
// leaves the tab on about:blank. On LOGIN_TIMEOUT the pause stays, and calling Login again with
// the same session keeps waiting without reloading the page. With no condition, the person is
// done once no tab shows the page the sign-in settled on (after its redirects). Only addresses,
// titles and cookie names are looked at.
func (a *Agent) Login(ctx context.Context, caller session.Caller, o LoginOptions) (LoginResult, error) {
	var res LoginResult
	target := page.NormalizeURL(o.URL)
	if u, err := url.Parse(target); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return res, invalid("login: url must be an http(s) address", `pass "url": "https://app.example/login"`)
	}
	explicit := strings.TrimSpace(o.Until) != ""
	cond, err := hitl.ParseUntil(o.Until, target)
	if err != nil {
		return res, err
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = defaultHumanWait
	}
	mgr := a.svc.Manager()
	// A sign-in already waiting on this session for this caller is joined, not started over: the
	// person may be half-way through the form.
	var joined *session.PauseInfo
	if s := mgr.Lookup(o.Session); s != nil {
		if p, ok := s.LoginPause(caller); ok {
			joined = &p
			if !explicit {
				if c, err := hitl.ParseUntil("", cmp.Or(s.LoginPage(p.ID), target)); err == nil {
					cond = c
				}
			}
		}
	}
	check := func(ctx context.Context, b *runtime.Browser) (bool, error) {
		var cookies []hitl.CookieName
		if cond.NeedsCookies() {
			var err error
			if cookies, err = b.CookieNames(ctx); err != nil {
				return false, err
			}
		}
		tabs := b.TabStates()
		if cond.Kind != hitl.LeftPage {
			// A condition the caller wrote asks about addresses and titles, and its answer is
			// seen (met at once, or a pause). It is asked of what the caller is shown of them,
			// stored and typed values hidden, so a pattern cannot test what a hidden value holds;
			// and each tab's text is shown as that tab's may be, so a pattern that looks for a
			// label finds none outside a secret's own sites.
			tabs = b.ShownTabStates()
		}
		return cond.Match(tabs, cookies), nil
	}
	var (
		id     string
		met    bool
		lastAt string
	)
	look := func(ctx context.Context, b *runtime.Browser) error {
		res.Session, id = b.Session().Name(), b.Session().ID()
		ok, err := check(ctx, b)
		met = ok
		lastAt = tabURL(b, "")
		return err
	}
	settled := ""
	if joined == nil {
		_, err := a.svc.Use(ctx, caller, o.Session, session.Drive, func(ctx context.Context, b *runtime.Browser) error {
			r, err := a.openCore(ctx, b, tools.OpenParams{URL: target, ObserveParams: tools.ObserveParams{Observe: "none"}}, true)
			if err != nil {
				return err
			}
			if r != nil && r.Error != nil {
				return r.Error
			}
			settled = settle(ctx, b)
			if !explicit {
				// The page to leave is the one the sign-in landed on: a single sign-on address
				// that redirects at once is not the person signing in.
				if c, err := hitl.ParseUntil("", settled); err == nil {
					cond = c
				}
			}
			return look(ctx, b)
		})
		if err != nil {
			return res, err
		}
		if met && explicit {
			res.Matched, res.Already, res.URL = cond.String(), true, a.publicURL(lastAt)
			return res, nil
		}
	} else if _, err := a.svc.Use(session.AllowWhilePaused(ctx, joined.ID), caller, o.Session, session.Read, look); err != nil {
		return res, err
	}
	s := mgr.Lookup(id)
	if s == nil {
		return res, action.New(session.CodeNotFound, "the session closed while the sign-in page opened", "Try again.")
	}
	release := s.Hold(session.HoldLogin)
	defer release()
	info := joined
	if info == nil {
		reason := o.Reason
		if reason == "" {
			reason = fmt.Sprintf("sign in on %s; the agent carries on once %s", hostOf(target), cond)
		}
		p, created, err := mgr.Pause(ctx, caller, id, session.PauseRequest{By: session.PauseByAuto, Kind: session.PauseLogin,
			Reason: reason, Private: a.svc.Config().HITL.LoginPrivate, Owner: caller.Owner, LoginPage: settled})
		if err != nil {
			return res, err
		}
		a.svc.Wrote(p.Reason)
		if !created {
			return res, action.New(session.CodePaused, fmt.Sprintf("session %q was paused by %s before the sign-in could start", res.Session, p.By),
				`Wait for the session.resumed event, or call human(action="wait"), then call login again.`)
		}
		info = &p
	}
	if o.OnPaused != nil {
		o.OnPaused(res.Session, *info)
	}
	started := info.Since
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(loginPoll)
	defer tick.Stop()
	wctx := session.AllowWhilePaused(ctx, info.ID)
	for {
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-s.Done():
			return res, action.New(session.CodeNotFound, fmt.Sprintf("session %q was closed during the sign-in", res.Session), "Start the login again.")
		case <-deadline.C:
			s.LoginTimedOut(info.ID)
			return res, action.New(hitl.CodeLoginTimeout,
				fmt.Sprintf("the sign-in on %s did not finish within %s (waiting for %s); session %q stays paused for the person",
					hostOf(target), timeout.Round(time.Second), cond, res.Session),
				`Call login again with the same url and session to keep waiting (the page is not reloaded), or human(action="cancel") to give up (the tab is cleared first).`)
		case <-tick.C:
		}
		if cur, ok := s.Paused(); !ok || cur.ID != info.ID {
			// The operator ended (or took over) the sign-in.
			if ok {
				return res, action.New(session.CodePaused, fmt.Sprintf("the sign-in on session %q was taken over by %s", res.Session, cur.By),
					`Wait for the session.resumed event, or call human(action="wait").`)
			}
			res.Matched, res.URL = "resumed by the operator", ""
			res.WaitedS = int(time.Since(started) / time.Second)
			return res, nil
		}
		if _, err := a.svc.Use(wctx, caller, id, session.Read, look); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return res, ctx.Err()
			}
			if action.CodeOf(err) == session.CodePaused {
				continue // the pause changed under the read; the check above says how
			}
			return res, err
		}
		if !met {
			continue
		}
		if _, err := mgr.EndLogin(caller, s, info.ID, session.LoginMet, nil); err != nil && action.CodeOf(err) != session.CodeNotPaused {
			return res, err
		}
		res.Matched, res.URL = cond.String(), a.publicURL(lastAt)
		res.WaitedS = int(time.Since(started) / time.Second)
		return res, nil
	}
}

// settle waits briefly for the active tab's address to stop changing (redirects made by the
// page's script), and returns it.
func settle(ctx context.Context, b *runtime.Browser) string {
	last := tabURL(b, "")
	for range 6 {
		select {
		case <-ctx.Done():
			return last
		case <-time.After(250 * time.Millisecond):
		}
		cur := tabURL(b, "")
		if cur == last {
			return cur
		}
		last = cur
	}
	return last
}

// endLogin gives up the caller's sign-in on s: the active tab is left on about:blank before the
// pause ends, so the agent never sees what the person typed or reached. cancel ends it at any
// time; otherwise (resume) only after the sign-in timed out.
func (a *Agent) endLogin(ctx context.Context, caller session.Caller, s *session.Session, info session.PauseInfo, cancel bool) (session.PauseInfo, error) {
	how := session.LoginAbandon
	if cancel {
		how = session.LoginCancel
	}
	clear := func() error {
		_, err := a.svc.Use(session.AllowClearWhilePaused(ctx, info.ID), caller, s.ID(), session.Drive, func(ctx context.Context, b *runtime.Browser) error {
			r, err := a.openCore(ctx, b, tools.OpenParams{URL: "about:blank", ObserveParams: tools.ObserveParams{Observe: "none"}}, true)
			if err == nil && r != nil && r.Error != nil {
				err = r.Error
			}
			return err
		})
		return err
	}
	return a.svc.Manager().EndLogin(caller, s, info.ID, how, clear)
}

// publicURL is an address an agent may see after a sign-in: no query or fragment, masked.
func (a *Agent) publicURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.RawQuery, u.Fragment, u.User = "", "", nil
	return a.svc.Mask(u.String())
}

// secretWait is how long a secret request blocks before SECRET_REQUEST_TIMEOUT.
const secretWait = 5 * time.Minute

// requestSecret asks the person for a secret and blocks until they provide it through the
// operator channel (or it becomes available for the session another way), or the time is up.
// The answer names the secret; it never carries the value.
func (a *Agent) requestSecret(ctx context.Context, c *tools.Call, sess string, pre []session.Notice, p tools.SecretParams) (*tools.Result, error) {
	if sess == "" {
		return a.finish(ctx, c, nil, pre, action.New(session.CodeNotFound, "a secret is requested for a session, and you have none",
			"Open the sign-in page first (open), then request the secret."))
	}
	caller := CallerOf(ctx, c)
	req, created, err := a.svc.RequestSecret(caller, sess, p.Name, p.Purpose, p.Domains)
	if err != nil {
		return a.finish(ctx, c, nil, pre, err)
	}
	src := a.svc.Secrets()
	known := func() bool {
		if m, err := src.Describe(req.Session, req.Name); err == nil && m.Readable && !m.Stale {
			return true
		}
		if h := a.svc.HostSecrets(); h != nil {
			for _, g := range h.Granted(caller.Owner) {
				if g.Name == req.Name {
					return true
				}
			}
		}
		return false
	}
	var notes []tools.Notice
	if created {
		notes = append(notes, tools.Notice{Type: runtime.EventSecretRequested,
			Text: fmt.Sprintf("Asked the person for %s (%s); they answer with `reya-browser secret provide %s %s`. Never ask for the value in chat.",
				req.Name, req.ID, req.Session, req.Name)})
	}
	stop := progress(c, "waiting for the person to provide "+req.Name, secretWait)
	err = a.svc.WaitSecret(ctx, req, secretWait, known)
	stop()
	if err == nil {
		// The value became known while this call waited for it, as it was meant to. The
		// answer below is built now and holds nothing the call captured before; what the call
		// was given (the name, the purpose, the sites) is judged again by the input check when
		// it returns (guardInput), and the notice made before the wait is left out.
		a.rebase(ctx)
		notes = nil
	}
	if err != nil {
		r := tools.ErrorResult(err)
		r.Notices = notes
		return a.finish(ctx, c, r, pre, nil)
	}
	// The session notices taken before the wait are from before the value was known too.
	return a.finish(ctx, c, &tools.Result{OK: true, Session: req.Session, Notices: notes,
		Data: map[string]any{"status": "provided", "name": req.Name},
		Text: fmt.Sprintf("%s was provided. Use it as <secret>%s</secret> in fill or act.", req.Name, req.Name)}, nil, nil)
}
