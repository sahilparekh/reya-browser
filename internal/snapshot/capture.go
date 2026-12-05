package snapshot

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/chromedp/cdproto/accessibility"
	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/domsnapshot"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// DefaultFrameTimeout bounds the capture of one cross-site frame; a frame
// that takes longer is reported as not ready instead of failing the
// snapshot. A busy machine needs well over half a second for a frame.
const DefaultFrameTimeout = 2 * time.Second

// CaptureOptions configures Capture.
type CaptureOptions struct {
	// Children returns the attached cross-site frame sessions whose parent
	// is s. Nil means cross-site frames are not captured.
	Children func(s *cdp.Session) []*cdp.Session
	// FrameTimeout bounds each cross-site frame. Zero means
	// DefaultFrameTimeout.
	FrameTimeout time.Duration
}

// Capture reads the page behind s (a page target's session) and its frames:
// the frame tree, a DOMSnapshot with layout, and the accessibility tree of
// every frame. No script runs in the page. If a frame navigates during the
// capture it is retried once, then DOCUMENT_CHANGED is returned.
func Capture(ctx context.Context, s *cdp.Session, o CaptureOptions) (*Raw, error) {
	if o.FrameTimeout <= 0 {
		o.FrameTimeout = DefaultFrameTimeout
	}
	raw := &Raw{}
	lm, err := cdproto.Call(ctx, s, page.GetLayoutMetrics, cdproto.Empty{})
	if err != nil {
		return nil, err
	}
	if v := lm.CSSLayoutViewport; v != nil {
		raw.ViewW, raw.ViewH = float64(v.ClientWidth), float64(v.ClientHeight)
		raw.ScrollX, raw.ScrollY = float64(v.PageX), float64(v.PageY)
	}
	var rs *RawSession
	for attempt := 0; attempt < 2; attempt++ {
		rs, err = captureSession(ctx, s, o, 0)
		if !errors.Is(err, errChanged) {
			break
		}
	}
	if errors.Is(err, errChanged) {
		return nil, action.DocumentChanged()
	}
	if err != nil {
		return nil, err
	}
	raw.Root = rs
	return raw, nil
}

var errChanged = errors.New("snapshot: a frame navigated during capture")

func frameList(ctx context.Context, s *cdp.Session) ([]RawFrame, error) {
	ft, err := cdproto.Call(ctx, s, page.GetFrameTree, cdproto.Empty{})
	if err != nil {
		return nil, err
	}
	var out []RawFrame
	var walk func(t *page.FrameTree)
	walk = func(t *page.FrameTree) {
		if t == nil || t.Frame == nil {
			return
		}
		out = append(out, RawFrame{ID: string(t.Frame.ID), ParentID: string(t.Frame.ParentID),
			LoaderID: string(t.Frame.LoaderID), URL: t.Frame.URL + t.Frame.URLFragment})
		for _, c := range t.ChildFrames {
			walk(c)
		}
	}
	walk(ft.FrameTree)
	return out, nil
}

func captureSession(ctx context.Context, s *cdp.Session, o CaptureOptions, depth int) (*RawSession, error) {
	rs := &RawSession{SessionID: string(s.ID()), TargetID: string(s.TargetID()),
		AX: map[string][]*accessibility.Node{}, AXErr: map[string]string{}}
	before, err := frameList(ctx, s)
	if err != nil {
		return nil, err
	}
	rs.Frames = before
	yes := true
	snap, err := cdproto.Call(ctx, s, domsnapshot.CaptureSnapshot, domsnapshot.CaptureSnapshotParams{
		ComputedStyles: CaptureStyles, IncludeDOMRects: &yes, IncludePaintOrder: &yes,
	})
	if err != nil {
		return nil, err
	}
	rs.DOM = &snap

	// The accessibility tree of every document in the snapshot, in parallel.
	frames := map[string]bool{}
	for _, d := range snap.Documents {
		if int(d.FrameID) >= 0 && int(d.FrameID) < len(snap.Strings) {
			frames[snap.Strings[d.FrameID]] = true
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for f := range frames {
		if f == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := cdproto.Call(ctx, s, accessibility.GetFullAXTree, accessibility.GetFullAXTreeParams{FrameID: cdproto.FrameID(f)})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				rs.AXErr[f] = "unreadable"
				return
			}
			rs.AX[f] = res.Nodes
		}()
	}

	// Cross-site frames, each on its own session, in parallel and bounded.
	var children []*cdp.Session
	if o.Children != nil && depth < maxFrameDepth {
		children = o.Children(s)
	}
	rs.Children = make([]*RawChild, len(children))
	for i, c := range children {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rc := &RawChild{FrameID: string(c.TargetID())}
			rs.Children[i] = rc
			owner, err := cdproto.Call(ctx, s, dom.GetFrameOwner, dom.GetFrameOwnerParams{FrameID: cdproto.FrameID(c.TargetID())})
			if err != nil {
				rc.Err = "owner not found"
				return
			}
			rc.OwnerBackend = int64(owner.BackendNodeID)
			cctx, cancel := context.WithTimeout(ctx, o.FrameTimeout)
			defer cancel()
			cs, err := captureSession(cctx, c, o, depth+1)
			if err != nil {
				if cctx.Err() != nil && ctx.Err() == nil {
					rc.Err = "timeout"
				} else {
					rc.Err = "unreadable"
				}
				return
			}
			rc.Session = cs
			if len(cs.Frames) > 0 {
				rc.URL = cs.Frames[0].URL
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	after, err := frameList(ctx, s)
	if err != nil {
		return nil, err
	}
	was := map[string]string{}
	for _, f := range before {
		was[f.ID] = f.LoaderID
	}
	for _, f := range after {
		if l, ok := was[f.ID]; ok && l != f.LoaderID && frames[f.ID] {
			return nil, errChanged
		}
	}
	return rs, nil
}
