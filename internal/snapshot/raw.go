package snapshot

import (
	"github.com/chromedp/cdproto/accessibility"
	"github.com/chromedp/cdproto/domsnapshot"
)

// Raw is what Capture reads from the browser and Build turns into a Tree. It
// is plain data so tests can record it once and build from it offline.
type Raw struct {
	Root *RawSession `json:"root"`
	// Viewport size and scroll offset of the top-level page (CSS pixels).
	ViewW   float64 `json:"view_w"`
	ViewH   float64 `json:"view_h"`
	ScrollX float64 `json:"scroll_x"`
	ScrollY float64 `json:"scroll_y"`
}

// RawSession is the capture of one CDP session: the top-level page or a
// cross-site frame, with the same-site frames that share its renderer.
type RawSession struct {
	SessionID string                             `json:"session"`
	TargetID  string                             `json:"target"`
	Frames    []RawFrame                         `json:"frames"`
	DOM       *domsnapshot.CaptureSnapshotResult `json:"dom"`
	AX        map[string][]*accessibility.Node   `json:"ax"` // by frame id
	AXErr     map[string]string                  `json:"ax_err,omitempty"`
	Children  []*RawChild                        `json:"children,omitempty"`
}

// RawFrame is one frame of a session's frame tree.
type RawFrame struct {
	ID       string `json:"id"`
	ParentID string `json:"parent,omitempty"`
	LoaderID string `json:"loader"`
	URL      string `json:"url"`
}

// RawChild is a cross-site frame: its owner <iframe> in the parent session
// and its own capture (nil when it could not be captured; Err says why).
type RawChild struct {
	FrameID      string      `json:"frame"`
	OwnerBackend int64       `json:"owner"`
	URL          string      `json:"url,omitempty"`
	Session      *RawSession `json:"session,omitempty"`
	Err          string      `json:"err,omitempty"`
}
