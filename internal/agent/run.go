package agent

import (
	"context"
	"encoding/json"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// browserFn is the core of a tool: it runs on a session's browser and returns the tool's result.
// Failures of the page are results (with Error set); a returned error is a failure of the call.
type browserFn func(ctx context.Context, b *runtime.Browser) (*tools.Result, error)

// run resolves the session for a call (ref, else the transport's, else the caller's current
// one), runs fn on it with the given access, and completes the result with every layer's notices.
func (a *Agent) run(ctx context.Context, c *tools.Call, ref string, acc session.Access, fn browserFn) (*tools.Result, error) {
	if ref == "" && c != nil {
		ref = c.Session
	}
	var (
		r          *tools.Result
		name, tab  string
		background []action.Notice
	)
	sn, err := a.svc.Use(ctx, CallerOf(ctx, c), ref, acc, func(ctx context.Context, b *runtime.Browser) error {
		name = b.Session().Name()
		// Every tab is judged by its own address and title before anything is noted of them,
		// and the result is judged before it leaves (gate.go).
		gen := b.Session().StrikeGen()
		b.SweepTabs()
		rc := recOf(ctx)
		if rc != nil {
			ctx = a.recBefore(ctx, c, rc, b)
		}
		res, err := fn(ctx, b)
		if err == nil && res != nil && res.Error != nil {
			// A step a pause cut short reports why the call stopped (Do adds the pause's details).
			err = session.StoppedByPause(ctx)
		}
		if err != nil {
			er := errResult(err)
			if res != nil {
				er.Notices = res.Notices
			}
			res = er
		}
		addTabNotices(res, b.Tabs.TakeNotices())
		// What the session is listed with that an agent gave is told to the service before
		// the result is judged: its name stands in every result.
		b.Session().WrittenNow()
		tab = b.Tabs.ActiveTab()
		background = b.Session().Notices()
		b.Session().TypingDone()
		if g := a.gate(b, res, gen); g != res {
			res, background = g, nil
		}
		r = res
		if rc != nil {
			a.recAfter(ctx, c, rc, b)
		}
		return err
	})
	if r != nil && err != nil && action.CodeOf(err) == session.CodePaused {
		if acc == session.Read {
			// A read a pause stopped returns nothing it saw: it may be the person's page.
			r = nil
		} else {
			// finish reports the pause, not the step it cut short, and keeps what the call did
			// before it (a batch's steps that ran).
			r.Error = nil
		}
	}
	if r != nil {
		addActionNotices(r, background)
		if r.Session == "" {
			r.Session = name
		}
		if r.Tab == "" {
			r.Tab = tab
		}
	}
	if r != nil {
		ctx = context.WithValue(ctx, gatedKey{}, true)
	}
	return a.finish(ctx, c, r, sn, err)
}

// decode decodes a call's arguments, or returns the finished error result.
func decode[T any](a *Agent, ctx context.Context, c *tools.Call) (T, *tools.Result) {
	p, err := tools.Decode[T](c.Args)
	if err != nil {
		r, _ := a.finish(ctx, c, nil, nil, err)
		return p, r
	}
	return p, nil
}

// fail finishes a call that failed before reaching a session.
func (a *Agent) fail(ctx context.Context, c *tools.Call, err error) (*tools.Result, error) {
	return a.finish(ctx, c, nil, nil, err)
}

// ---- page actions ----

// actSpec is one input action on a tab.
type actSpec struct {
	tab       string
	targets   []string
	observe   string
	maxTokens int
	// quiet runs the action inside a batch: no observation and no follow-up snapshot.
	quiet bool
	// pureInput says the action only sends one input gesture (a click): no script of the
	// agent's runs and no field is set by script, so an action stopped before its input went
	// out did nothing.
	pureInput bool
	// paceKind, when set, waits for the session's per-site budget first: a navigation to
	// paceURL (or a reload or history step of the tab), or an action on the tab's site.
	paceKind pace.Kind
	paceURL  string
	run      func(ctx context.Context, p *page.Page, cm page.Common) *action.Result
}

// pageAct runs an input action with the tab layer around it (stale refs, dialogs, popups). When
// the action moved the agent to another tab (a followed popup, or back to the opener when the
// popup closed), the observation is of the tab the agent is on now.
func (a *Agent) pageAct(ctx context.Context, b *runtime.Browser, s actSpec) (*tools.Result, error) {
	mode, note := observeMode(s.observe, "diff")
	if s.quiet {
		mode, note = "none", nil
	}
	cm := page.Common{Observe: mode, MaxTokens: a.budget(s.maxTokens)}
	var paced *tools.Notice
	if s.paceKind != "" {
		target := s.paceURL
		if target == "" {
			target = tabURL(b, s.tab)
		}
		n, err := a.pace(ctx, b, target, s.paceKind)
		if err != nil {
			r := errResult(err)
			r.Tab = s.tab
			return r, nil
		}
		paced = n
	}
	seq := b.DocumentSeq()
	out, err := b.Act(ctx, runtime.ActOptions{Tab: s.tab, Targets: s.targets, PureInput: s.pureInput}, func(ctx context.Context, p *page.Page) *action.Result {
		return s.run(ctx, p, cm)
	})
	if err != nil {
		r := errResult(err)
		addTabNotices(r, out.Notices)
		r.Tab = out.Active
		if paced != nil {
			r.Notices = append(r.Notices, *paced)
		}
		a.checkWall(ctx, b, r, out.Active, seq, s.paceURL)
		return r, nil
	}
	r := fromAction(out.Result)
	if paced != nil {
		r.Notices = append(r.Notices, *paced)
	}
	if note != nil {
		r.Notices = append(r.Notices, *note)
	}
	// The tab layer reports popups and dialogs with their ids; drop the page engine's shorter
	// notices of the same kind.
	tabTypes := map[string]bool{}
	for _, n := range out.Notices {
		tabTypes[n.Type] = true
	}
	if len(tabTypes) > 0 {
		kept := r.Notices[:0]
		for _, n := range r.Notices {
			if !tabTypes[n.Type] {
				kept = append(kept, n)
			}
		}
		r.Notices = kept
	}
	addTabNotices(r, out.Notices)
	r.Tab = out.Active
	// An action that a dialog or a closing tab interrupted after it acted is already reported as
	// done by the runtime, with what happened; nothing else is turned into success here.
	if r.OK && mode != "none" && out.Active != "" && out.Active != out.Tab {
		a.observeInto(ctx, b, r, out.Active, "diff", cm.MaxTokens)
		r.Changed = true
		kept := r.Notices[:0]
		for _, n := range r.Notices {
			if n.Type != "snapshot_failed" {
				kept = append(kept, n)
			}
		}
		r.Notices = kept
	}
	a.checkWall(ctx, b, r, out.Active, seq, s.paceURL)
	return r, nil
}

// observeNow returns an observation of a tab without acting on it: a diff against the last one
// the agent saw of that tab, or the whole page when it has seen none.
func observeNow(ctx context.Context, b *runtime.Browser, tab, mode string, maxTokens int) *action.Result {
	p, _, err := b.Page(tab)
	if err != nil {
		return action.Fail("observe", err)
	}
	return p.Observe(ctx, page.ObserveOptions{Common: page.Common{Observe: mode, MaxTokens: maxTokens}})
}

// observeInto replaces r's observation with one of tab.
func (a *Agent) observeInto(ctx context.Context, b *runtime.Browser, r *tools.Result, tab, mode string, maxTokens int) {
	o := observeNow(ctx, b, tab, mode, maxTokens)
	if o == nil || o.Error != nil {
		return
	}
	if s := o.Snapshot; s != nil {
		r.Snapshot = &tools.Snapshot{Kind: s.Mode, Refs: s.Refs, Text: s.Text, Truncated: s.Truncated}
		b.SetRefTab(tab)
	}
	r.URL, r.Title, r.Tab = o.URL, o.Title, tab
}

// stepArgs returns a batch step's arguments with the observation turned off.
func stepArgs(args map[string]any, observe bool) (json.RawMessage, error) {
	m := make(map[string]any, len(args)+1)
	for k, v := range args {
		m[k] = v
	}
	if observe {
		m["observe"] = "none"
	}
	return json.Marshal(m)
}
