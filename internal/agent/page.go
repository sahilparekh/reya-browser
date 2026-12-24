package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	cdproto "github.com/chromedp/cdproto/cdp"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
	"github.com/sahilparekh/reya-browser/internal/tabs"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// withHumanize applies a call's input style to the page actions it runs; empty keeps the
// session's.
func withHumanize(ctx context.Context, style string) context.Context {
	if style == "" {
		return ctx
	}
	m, err := input.ParseMode(style)
	if err != nil {
		return ctx // the schema allows only off, fast and careful
	}
	return page.WithInputMode(ctx, m)
}

// ---- open ----

func (a *Agent) open(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.OpenParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	ref := p.Session
	var pre []tools.Notice
	if p.Profile != "" || p.Headless != nil {
		name, sn, note, err := a.ensureSession(ctx, c, p.Session, p.Profile, p.Headless)
		if err != nil {
			return a.finish(ctx, c, nil, sn, err)
		}
		ref = name
		pre = sessionNotices(sn)
		if note != "" {
			pre = append(pre, tools.Notice{Type: "session.mode", Text: note})
		}
	}
	r, err := a.run(ctx, c, ref, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.openCore(ctx, b, p, false)
	})
	if r != nil && len(pre) > 0 {
		for i := range pre {
			pre[i].Text = a.svc.Mask(pre[i].Text)
		}
		r.Notices = append(pre, r.Notices...)
	}
	return r, err
}

// ensureSession returns the session an open with a profile or a window mode runs on: the named
// session (by default one named after the profile, or the caller's current one), created with
// that profile and mode when it does not exist. A running session keeps its mode; note says so.
func (a *Agent) ensureSession(ctx context.Context, c *tools.Call, name, prof string, headless *bool) (string, []session.Notice, string, error) {
	caller := CallerOf(ctx, c)
	if name == "" {
		name = prof
	}
	mgr := a.svc.Manager()
	info, sn, err := mgr.Get(ctx, caller, name)
	if err == nil {
		if prof != "" && info.Profile != prof {
			return "", sn, "", action.New(tools.CodeInvalidParams,
				fmt.Sprintf("session %q does not use profile %q", info.Name, prof),
				fmt.Sprintf(`Leave out "session" to use a session named %q, or open without "profile".`, prof))
		}
		note := ""
		if headless != nil && *headless != info.Headless {
			note = fmt.Sprintf("session %q already runs %s; close it and open again to change", info.Name, modeName(info.Headless))
		}
		return info.Name, sn, note, nil
	}
	if action.CodeOf(err) != session.CodeNotFound {
		return "", sn, "", err
	}
	s, sn2, err := mgr.Create(ctx, caller, session.Config{Name: name, Profile: prof, CreateProfile: prof != "", Headless: headless})
	sn = append(sn, sn2...)
	if err != nil {
		return "", sn, "", err
	}
	return s.Name(), sn, "", nil
}

// modeName names a window mode.
func modeName(headless bool) string {
	if headless {
		return "headless (no window)"
	}
	return "with a window"
}

func (a *Agent) openCore(ctx context.Context, b *runtime.Browser, p tools.OpenParams, quiet bool) (*tools.Result, error) {
	mode, note := observeMode(p.Observe, "full")
	if quiet {
		mode, note = "none", nil
	}
	budget := a.budget(p.MaxTokens)
	ctx = withPace(ctx, p.Pace)
	if !p.NewTab && p.URL != "" && b.NeedsOwnTab(p.URL) {
		p.NewTab = true
		if note == nil {
			note = &tools.Notice{Type: "tab.new", Text: "opened in a new tab: the address holds a stored secret, and the page in the tab before is not on the secret's own site"}
		}
	}
	if p.NewTab && p.URL != "" && b.HoldsValue(p.URL) {
		if _, err := b.Tabs.Open(ctx, "about:blank", false); err != nil {
			return nil, err
		}
		p.NewTab = false // it is the active tab now
	}
	if p.NewTab {
		if p.URL == "" {
			return nil, invalid(`new_tab needs "url"`, `add "url", or use go without new_tab`)
		}
		paced, err := a.pace(ctx, b, p.URL, pace.Navigation)
		if err != nil {
			return nil, err
		}
		seq := b.DocumentSeq()
		info, err := b.Tabs.Open(ctx, p.URL, false)
		if err != nil {
			return nil, err
		}
		pg, tab, err := b.Page(info.ID)
		if err != nil {
			return nil, err
		}
		w := page.WaitOptions{Common: page.Common{Observe: mode, MaxTokens: budget, TimeoutMS: 30000}, Load: "load"}
		if p.WaitUntil == "domcontentloaded" {
			w.Load = "domcontentloaded"
		} else if p.WaitUntil == "networkidle" {
			w.Load, w.NetworkIdle = "", true
		} else if p.WaitUntil == "none" {
			w.Load, w.TimeMS = "", 1
		}
		r := fromAction(pg.Wait(ctx, w))
		r.Tab = tab
		if r.Snapshot != nil {
			b.SetRefTab(tab)
		}
		if paced != nil {
			r.Notices = append(r.Notices, *paced)
		}
		if note != nil {
			r.Notices = append(r.Notices, *note)
		}
		r.Changed = true
		a.checkWall(ctx, b, r, tab, seq, p.URL)
		return r, nil
	}
	navMode := mode
	if p.WaitUntil == "networkidle" {
		navMode = "none"
	}
	r, err := a.pageAct(ctx, b, actSpec{observe: navMode, maxTokens: budget, quiet: quiet,
		paceKind: pace.Navigation, paceURL: p.URL,
		run: func(ctx context.Context, pg *page.Page, cm page.Common) *action.Result {
			if navMode == "full" {
				cm.Observe = "full"
			}
			if p.WaitUntil == "none" {
				cm.Settle = "none"
			}
			switch p.Go {
			case "back":
				return pg.Back(ctx, cm)
			case "forward":
				return pg.Forward(ctx, cm)
			case "reload":
				return pg.Reload(ctx, cm)
			}
			return pg.Navigate(ctx, page.NavigateOptions{Common: cm, URL: p.URL})
		}})
	if err != nil || !r.OK || ctx.Err() != nil {
		// A pause that started in this step (a wall) ends the call here.
		return r, err
	}
	if p.WaitUntil == "networkidle" {
		pg, _, perr := b.Page(r.Tab)
		if perr != nil {
			return r, nil
		}
		w := fromAction(pg.Wait(ctx, page.WaitOptions{Common: page.Common{Observe: mode, MaxTokens: budget, TimeoutMS: 30000}, NetworkIdle: true}))
		w.Notices = append(r.Notices, w.Notices...)
		w.Tab, w.Changed = r.Tab, true
		if w.Snapshot != nil {
			b.SetRefTab(r.Tab)
		}
		r = w
	}
	if note != nil {
		r.Notices = append(r.Notices, *note)
	}
	return r, nil
}

// ---- snapshot ----

func (a *Agent) snapshot(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.SnapshotParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Read, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		pg, tab, err := b.Page(p.Tab)
		if err != nil {
			return nil, err
		}
		r := fromAction(pg.Snapshot(ctx, page.SnapshotOptions{
			Mode: p.Mode, Scope: page.Locator{Target: p.Scope}, Query: p.Query, MaxTokens: a.budget(p.MaxTokens),
		}))
		r.Tab = tab
		if r.Snapshot != nil {
			b.SetRefTab(tab)
		}
		return r, nil
	})
}

// ---- click ----

func (a *Agent) click(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.ClickParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.clickCore(ctx, b, p, false)
	})
}

func (a *Agent) clickCore(ctx context.Context, b *runtime.Browser, p tools.ClickParams, quiet bool) (*tools.Result, error) {
	ctx = withHumanize(ctx, p.Humanize)
	mods := append([]string(nil), p.Modifiers...)
	if p.NewTab {
		mods = append(mods, "ControlOrMeta")
	}
	return a.pageAct(ctx, b, actSpec{tab: p.Tab, targets: []string{p.Target}, observe: p.Observe, quiet: quiet, pureInput: p.Count <= 1,
		paceKind: pace.Action,
		run: func(ctx context.Context, pg *page.Page, cm page.Common) *action.Result {
			return pg.Click(ctx, page.ClickOptions{Common: cm, Locator: page.Locator{Target: p.Target},
				Button: p.Button, Count: p.Count, Modifiers: mods})
		}})
}

// ---- fill ----

func (a *Agent) fill(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.FillParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.fillCore(ctx, b, p, false)
	})
}

func (a *Agent) fillCore(ctx context.Context, b *runtime.Browser, p tools.FillParams, quiet bool) (*tools.Result, error) {
	ctx = withHumanize(ctx, p.Humanize)
	fields := p.Fields
	if p.Target != "" {
		fields = append(tools.FieldList{{Target: p.Target, Value: p.Value}}, fields...)
	}
	if len(fields) == 0 {
		return nil, invalid("nothing to fill", `add "fields": {"@e3": "text"}, or "target" and "value"`)
	}
	targets := make([]string, 0, len(fields)+1)
	for _, f := range fields {
		targets = append(targets, f.Target)
	}
	submit := strings.TrimSpace(p.Submit)
	if submit != "" && !strings.EqualFold(submit, "enter") {
		targets = append(targets, submit)
	}
	var uploads []tabs.UploadedFile
	var paceKind pace.Kind
	if submit != "" {
		paceKind = pace.Action // submitting sends the form
	}
	r, err := a.pageAct(ctx, b, actSpec{tab: p.Tab, targets: targets, observe: p.Observe, quiet: quiet, paceKind: paceKind,
		run: func(ctx context.Context, pg *page.Page, cm page.Common) *action.Result {
			step := page.Common{Observe: "none", Settle: cm.Settle}
			var steps []page.Step
			for _, f := range fields {
				steps = append(steps, a.fieldStep(b, pg, p.Tab, f, p.Append, step, &uploads))
			}
			switch {
			case submit == "":
			case strings.EqualFold(submit, "enter"):
				steps = append(steps, page.Step{Tool: "press", Run: func(ctx context.Context) *action.Result {
					return pg.Press(ctx, page.PressOptions{Common: step, Keys: "Enter"})
				}})
			default:
				steps = append(steps, page.Step{Tool: "click", Run: func(ctx context.Context) *action.Result {
					return pg.Click(ctx, page.ClickOptions{Common: step, Locator: page.Locator{Target: submit}})
				}})
			}
			if len(steps) == 1 && submit == "" {
				// One field: run it alone so its error is reported as is, then observe.
				res := steps[0].Run(ctx)
				if res == nil || res.Error != nil || cm.Observe == "none" {
					return res
				}
				o := pg.Observe(ctx, page.ObserveOptions{Common: page.Common{Observe: cm.Observe, MaxTokens: cm.MaxTokens}})
				if o != nil && o.Error == nil {
					res.Snapshot, res.URL, res.Title = o.Snapshot, o.URL, o.Title
					res.Changed = res.Changed || o.Changed
				}
				return res
			}
			return pg.Batch(ctx, page.BatchOptions{Common: cm, Steps: steps})
		}})
	if r != nil && len(uploads) > 0 {
		if m, ok := r.Data.(map[string]any); ok {
			m["uploaded"] = uploads
		} else if r.Data == nil {
			r.Data = map[string]any{"uploaded": uploads}
		}
	}
	return r, err
}

// fieldStep sets one field: text (and native selects) through Fill, true/false through Check, a
// list through Select, or as files when the element takes files.
func (a *Agent) fieldStep(b *runtime.Browser, pg *page.Page, tab string, f tools.Field, appendText bool, cm page.Common, uploads *[]tabs.UploadedFile) page.Step {
	loc := page.Locator{Target: f.Target}
	if s, ok := f.Value.String(); ok {
		return page.Step{Tool: "fill", Run: func(ctx context.Context) *action.Result {
			return nameField(pg.Fill(ctx, page.FillOptions{Common: cm, Locator: loc, Text: s, Append: appendText}), f.Target)
		}}
	}
	if v, ok := f.Value.Bool(); ok {
		return page.Step{Tool: "check", Run: func(ctx context.Context) *action.Result {
			return pg.Check(ctx, page.CheckOptions{Common: cm, Locator: loc, Checked: &v})
		}}
	}
	items, _ := f.Value.List()
	return page.Step{Tool: "select", Run: func(ctx context.Context) *action.Result {
		res := pg.Select(ctx, page.SelectOptions{Common: cm, Locator: loc, Values: items})
		if res == nil || res.Error == nil || res.Error.Code != action.CodeNotASelect || !looksLikePaths(items) {
			return res
		}
		return a.upload(ctx, b, pg, tab, f.Target, items, uploads)
	}}
}

// nameField says which field a secret refusal is about, so an agent filling several fields
// learns which one was refused (by its ref and the secret's name, never a value).
func nameField(r *action.Result, target string) *action.Result {
	if r == nil || r.Error == nil || !strings.HasPrefix(string(r.Error.Code), "SECRET_") {
		return r
	}
	e := *r.Error
	e.Message = "field " + target + ": " + e.Message
	r.Error = &e
	return r
}

// looksLikePaths reports whether every item is an absolute file path (in the form of the
// system the tool runs on, "C:\..." on Windows) or one under the home folder ("~/").
func looksLikePaths(items []string) bool {
	if len(items) == 0 {
		return false
	}
	for _, s := range items {
		if !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "~/") && !filepath.IsAbs(s) {
			return false
		}
	}
	return true
}

// upload gives files to a file input, or to the file chooser a control opens.
func (a *Agent) upload(ctx context.Context, b *runtime.Browser, pg *page.Page, tab, target string, paths []string, uploads *[]tabs.UploadedFile) *action.Result {
	req := tabs.UploadRequest{Tab: tab, Paths: paths}
	if n, ok := snapshot.ParseRef(target); ok {
		e, found := pg.Refs().Lookup(n)
		if !found {
			return action.Fail("upload", action.StaleUnknown(target))
		}
		req.BackendNodeID = cdproto.BackendNodeID(e.Key.Backend)
	} else {
		req.Selector = target
	}
	req.Click = func(ctx context.Context) error {
		r := pg.Click(ctx, page.ClickOptions{Common: page.Common{Observe: "none", Settle: "none"}, Locator: page.Locator{Target: target}})
		if r != nil && r.Error != nil {
			return r.Error
		}
		return nil
	}
	res, err := b.Tabs.Upload(ctx, req)
	if err != nil {
		return action.Fail("upload", err)
	}
	*uploads = append(*uploads, res.Uploaded...)
	r := &action.Result{OK: true, Tool: "upload", Changed: true}
	r.Set("via", res.Via)
	return r
}

// ---- act ----

func (a *Agent) act(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.ActParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		return a.actCore(ctx, b, p, false)
	})
}

func (a *Agent) actCore(ctx context.Context, b *runtime.Browser, p tools.ActParams, quiet bool) (*tools.Result, error) {
	ctx = withHumanize(ctx, p.Humanize)
	targets := []string{p.Target}
	if p.To != "" {
		targets = append(targets, p.To)
	}
	loc := page.Locator{Target: p.Target}
	var paceKind pace.Kind
	if p.Action == "press" || (p.Action == "mouse" && p.Mouse != "" && p.Mouse != "move" && p.Mouse != "wheel") {
		paceKind = pace.Action // a key or a mouse button can submit or follow a link
	}
	return a.pageAct(ctx, b, actSpec{tab: p.Tab, targets: targets, observe: p.Observe, quiet: quiet, paceKind: paceKind,
		run: func(ctx context.Context, pg *page.Page, cm page.Common) *action.Result {
			switch p.Action {
			case "press":
				return pg.Press(ctx, page.PressOptions{Common: cm, Locator: loc, Keys: p.Keys})
			case "type":
				name := p.Target
				if name == "" {
					name = "(focused)"
				}
				return nameField(pg.Type(ctx, page.TypeOptions{Common: cm, Locator: loc, Text: p.Text}), name)
			case "hover":
				return pg.Hover(ctx, page.HoverOptions{Common: cm, Locator: loc})
			case "scroll":
				return pg.Scroll(ctx, page.ScrollOptions{Common: cm, Locator: loc, Direction: p.Direction, Amount: p.Amount})
			case "drag":
				return pg.Drag(ctx, page.DragOptions{Common: cm, From: loc, To: page.Locator{Target: p.To}})
			case "focus":
				return pg.Focus(ctx, page.FocusOptions{Common: cm, Locator: loc})
			case "mouse":
				m := p.Mouse
				if m == "" {
					m = "move"
				}
				return pg.Mouse(ctx, page.MouseOptions{Common: cm, Action: m, X: p.X, Y: p.Y})
			}
			return action.Fail("act", invalid(fmt.Sprintf("unknown action %q", p.Action), "use press, type, hover, scroll, drag, focus or mouse"))
		}})
}

// ---- eval ----

func (a *Agent) eval(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.EvalParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	return a.run(ctx, c, p.Session, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		tab := p.Tab
		if tab == "" {
			tab = b.Tabs.ActiveTab()
		}
		if err := b.EvalBegin(ctx, tab); err != nil {
			return nil, err
		}
		// From here on the tab's sites are tainted for the session: no secret is typed there. The
		// tab can change site while the call waits for the page, and the script can end up in a
		// document that replaced the one first found, so the marks are taken again once the page
		// is held, from the document the script ran in, and from the tab after it.
		defer func() {
			if _, err := b.Tabs.Target(tab); err == nil { // a script may close its own tab
				b.TaintEval(context.WithoutCancel(ctx), tab)
			}
		}()
		// With a target, the page engine binds the element as el (and this).
		expr := p.Expression
		return a.pageAct(ctx, b, actSpec{tab: tab, targets: []string{p.Target}, observe: "none",
			run: func(ctx context.Context, pg *page.Page, cm page.Common) *action.Result {
				cm.TimeoutMS = p.TimeoutMS
				return pg.Eval(ctx, page.EvalOptions{Common: cm, Expression: expr, Locator: page.Locator{Target: p.Target}, World: p.World,
					Before: func(ctx context.Context) error { return b.EvalBegin(ctx, tab) },
					RanIn:  func(origin string) { b.TaintEvalRanIn(context.WithoutCancel(ctx), tab, origin) }})
			}})
	})
}
