package page

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// SnapshotOptions are the parameters of Snapshot.
type SnapshotOptions struct {
	// Mode is interactive (default: controls, headings, landmarks, live
	// regions) or full (also text, images, list items and table rows).
	Mode string
	// Scope, if set, limits the snapshot to the subtree of an element.
	Scope Locator
	// Query keeps lines that match (substring or /regexp/i) and their ancestors.
	Query string
	// Viewport is auto (default), visible or all.
	Viewport string
	// MaxTokens bounds the text (default 3000).
	MaxTokens int
	// URLs prints link targets.
	URLs bool
}

func nowTime() time.Time { return time.Now() }

// Snapshot reads the page as an outline with @eN refs for the elements an
// agent can act on. Refs stay the same across snapshots while the element
// exists.
func (p *Page) Snapshot(ctx context.Context, o SnapshotOptions) *action.Result {
	start := time.Now()
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return p.finish(action.Fail("snapshot", err), start)
	}
	defer unlock()
	r := &action.Result{Tool: "snapshot"}
	if err := p.check(ctx); err != nil {
		r.Error = action.AsError(err)
		return p.finish(r, start)
	}
	if open, msg := p.dialogOpen(); open {
		r.Error = action.DialogOpen(p.Mask(msg))
		return p.finish(r, start)
	}
	if err := p.snapshot(ctx, r, o); err != nil {
		r.Error = p.mapErr(err)
	}
	ns := p.navState(ctx)
	r.URL, r.Title = ns.url, ns.title
	return p.finish(r, start)
}

func (p *Page) snapshot(ctx context.Context, r *action.Result, o SnapshotOptions) error {
	mode := snapshot.Interactive
	switch strings.ToLower(o.Mode) {
	case "", "interactive":
	case "full":
		mode = snapshot.Full
	default:
		return action.InvalidArgs("snapshot", "mode", "must be interactive or full", "interactive")
	}
	vp := snapshot.ViewAuto
	switch strings.ToLower(o.Viewport) {
	case "", "auto":
	case "visible":
		vp = snapshot.ViewVisible
	case "all":
		vp = snapshot.ViewAll
	default:
		return action.InvalidArgs("snapshot", "viewport", "must be auto, visible or all", "auto")
	}
	if o.MaxTokens < 0 {
		return action.InvalidArgs("snapshot", "max_tokens", "is negative", "a positive number such as 3000")
	}
	max := o.MaxTokens
	if max == 0 {
		max = snapshot.DefaultMaxTokens
	}
	var scope *snapshot.Node
	var t *snapshot.Tree
	if strings.TrimSpace(o.Scope.Target) != "" {
		sp, err := o.Scope.spec()
		if err != nil {
			return err
		}
		h, err := p.resolve(ctx, sp)
		if err != nil {
			return err
		}
		if t, err = p.captureReady(ctx, snapshotFrameWait); err != nil {
			return err
		}
		scope = t.Find(func(n *snapshot.Node) bool { return n.Key == h.key })
		if scope == nil {
			return action.NotVisible(h.desc(), "it is not in the accessibility tree (hidden or presentational)")
		}
	}
	var s *snapshot.Snapshot
	if t != nil {
		p.mu.Lock()
		p.seq++
		seq := p.seq
		p.mu.Unlock()
		s = snapshot.Render(t, p.reg, snapshot.RenderOptions{Mode: mode, URLs: o.URLs, Scope: scope, Seq: seq, Tab: p.o.Tab})
	} else {
		var err error
		if s, _, err = p.render(ctx, mode, o.URLs, nil, snapshotFrameWait); err != nil {
			return err
		}
	}
	txt := s.Text(snapshot.TextOptions{MaxTokens: max, Viewport: vp, Query: o.Query})
	if scope == nil && mode == snapshot.Interactive && o.Query == "" {
		// Later actions diff against what the agent saw last.
		p.mu.Lock()
		p.last = s
		p.mu.Unlock()
	}
	r.Snapshot = &action.Observation{Mode: string(mode), Snap: s.Seq, Refs: len(s.Refs), Tokens: txt.Tokens,
		Truncated: txt.Truncated, Text: txt.Text}
	if o.Query != "" {
		r.Set("matches", txt.Matches)
	}
	if txt.Truncated {
		r.AddNotice("snapshot_truncated", fmt.Sprintf("snapshot cut to %d tokens; %d refs left out", txt.Tokens, txt.Omitted.Total()),
			map[string]any{"above": txt.Omitted.Above, "below": txt.Omitted.Below, "side": txt.Omitted.Side})
	}
	return nil
}
