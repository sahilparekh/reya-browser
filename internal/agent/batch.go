package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// batchObserve are the step tools that take an observe parameter.
var batchObserve = map[string]bool{"open": true, "click": true, "fill": true, "act": true}

func (a *Agent) batch(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.BatchParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	for i, st := range p.Steps {
		if s, _ := st.Args["session"].(string); s != "" && s != p.Session {
			return a.fail(ctx, c, invalid(fmt.Sprintf("steps[%d].args.session: a batch runs on one session", i),
				`move "session" to the batch itself`))
		}
		if st.Tool == "open" && st.Args["profile"] != nil {
			return a.fail(ctx, c, invalid(fmt.Sprintf("steps[%d].args.profile: a batch cannot switch profiles", i),
				`open the profile first, then run the batch`))
		}
	}
	ctx = withHumanize(ctx, p.Humanize) // a step's own style wins
	return a.run(ctx, c, p.Session, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		out := &tools.Result{OK: true}
		var steps []map[string]any
		var firstErr *action.Error
		for i, st := range p.Steps {
			if ctx.Err() != nil {
				// Cancelled midway: the steps that ran are reported with the cancellation.
				if firstErr == nil {
					firstErr = action.Cancelled()
				}
				break
			}
			c.Report(float64(i), float64(len(p.Steps)), fmt.Sprintf("step %d/%d: %s", i+1, len(p.Steps), st.Tool))
			sctx, rs := a.recStepBegin(ctx, b, i, st)
			r, err := a.batchStep(sctx, c, b, st)
			if err != nil {
				r = errResult(err)
			}
			a.recStepEnd(rs, b, r)
			out.Notices = append(out.Notices, r.Notices...)
			out.Changed = out.Changed || r.Changed
			if r.URL != "" {
				out.URL, out.Title = r.URL, r.Title
			}
			rec := map[string]any{"step": i, "tool": st.Tool, "ok": r.Error == nil}
			if r.Changed {
				rec["changed"] = true
			}
			if r.URL != "" {
				rec["url"] = r.URL
			}
			if r.Tab != "" {
				rec["tab"] = r.Tab
			}
			if r.Data != nil {
				rec["data"] = r.Data
			}
			if r.Error != nil {
				rec["error"] = map[string]any{"code": string(r.Error.Code), "message": r.Error.Message}
				if firstErr == nil {
					firstErr = action.BatchAborted(i, st.Tool, r.Error)
				}
			}
			steps = append(steps, rec)
			if r.Error != nil && (!p.ContinueOnError || secretRefusal(r.Error) || refusedInData(r.Data)) {
				// A refused secret always ends the batch: no later step may type anything.
				break
			}
		}
		out.Data = map[string]any{"steps": steps}
		// One observation at the end: a diff against what the agent saw last, or the whole page
		// when a snapshot step took refs the agent has not seen.
		mode := "diff"
		for _, st := range p.Steps[:len(steps)] {
			if st.Tool == "snapshot" {
				mode = "full"
			}
		}
		if ctx.Err() == nil {
			a.observeInto(ctx, b, out, b.Tabs.ActiveTab(), mode, a.maxTokens)
		}
		if firstErr != nil {
			out.Error, out.OK = firstErr, false
		}
		return out, nil
	})
}

// batchStep runs one step of a batch without observing.
func (a *Agent) batchStep(ctx context.Context, c *tools.Call, b *runtime.Browser, st tools.BatchStep) (*tools.Result, error) {
	raw, err := stepArgs(st.Args, batchObserve[st.Tool])
	if err != nil {
		return nil, err
	}
	switch st.Tool {
	case "open":
		p, err := tools.Decode[tools.OpenParams](raw)
		if err != nil {
			return nil, err
		}
		return a.openCore(ctx, b, p, true)
	case "snapshot":
		p, err := tools.Decode[tools.SnapshotParams](raw)
		if err != nil {
			return nil, err
		}
		pg, tab, err := b.Page(p.Tab)
		if err != nil {
			return nil, err
		}
		ar := pg.Snapshot(ctx, page.SnapshotOptions{Mode: p.Mode, Scope: page.Locator{Target: p.Scope}, Query: p.Query,
			MaxTokens: a.budget(p.MaxTokens)})
		r := fromAction(ar)
		if r.Snapshot != nil {
			b.SetRefTab(tab)
			r.Data = map[string]any{"refs": r.Snapshot.Refs}
		}
		r.Snapshot, r.Tab = nil, tab
		return r, nil
	case "click":
		p, err := tools.Decode[tools.ClickParams](raw)
		if err != nil {
			return nil, err
		}
		return a.clickCore(ctx, b, p, true)
	case "fill":
		p, err := tools.Decode[tools.FillParams](raw)
		if err != nil {
			return nil, err
		}
		return a.fillCore(ctx, b, p, true)
	case "act":
		p, err := tools.Decode[tools.ActParams](raw)
		if err != nil {
			return nil, err
		}
		return a.actCore(ctx, b, p, true)
	case "wait":
		p, err := tools.Decode[tools.WaitParams](raw)
		if err != nil {
			return nil, err
		}
		if p.For == "human" {
			return nil, notImplemented("waiting for a human hand-back", "end the batch and ask the user in chat")
		}
		return a.waitCore(ctx, c, b, p, true)
	case "tabs":
		p, err := tools.Decode[tools.TabsParams](raw)
		if err != nil {
			return nil, err
		}
		return a.tabsCore(ctx, b, p, true)
	case "dialog":
		p, err := tools.Decode[tools.DialogParams](raw)
		if err != nil {
			return nil, err
		}
		return a.dialogCore(ctx, b, p, true)
	}
	return nil, invalid(fmt.Sprintf("%s cannot run in a batch", st.Tool), "use open, snapshot, click, fill, act, wait, tabs or dialog")
}

// secretRefusal reports whether an error is, or wraps, a refused or unavailable secret: a
// multi-field fill reports its refusal inside the page engine's own batch error.
func secretRefusal(e *action.Error) bool {
	var err error = e
	for err != nil {
		if ae, ok := err.(*action.Error); ok && ae != nil && refusalCode(ae.Code) {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

func refusalCode(c action.Code) bool {
	s := string(c)
	return strings.HasPrefix(s, "SECRET_") || strings.HasPrefix(s, "VAULT_") || c == runtime.CodeSecretsOff
}

// refusedInData reports whether a step's per-field results hold a secret refusal.
func refusedInData(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if k == "code" {
				if s, ok := x.(string); ok && refusalCode(action.Code(s)) {
					return true
				}
			}
			if refusedInData(x) {
				return true
			}
		}
	case []any:
		for _, x := range t {
			if refusedInData(x) {
				return true
			}
		}
	case []map[string]any:
		for _, x := range t {
			if refusedInData(x) {
				return true
			}
		}
	case *action.Error:
		return t != nil && secretRefusal(t)
	}
	return false
}
