package tabs

import (
	"context"

	"github.com/chromedp/cdproto/target"
	"github.com/sahilparekh/reya-browser/internal/targets"
)

// Engine is what the page-interaction engine needs from the tab layer. A
// *Tracker implements it. The usual sequence for one input action is:
//
//	if err := e.CheckRef(ref, refTab); err != nil { … }   // a ref from another tab
//	if err := e.Blocked(tab); err != nil { … }            // a dialog waits on the tab
//	mk := e.BeginAction(tab)
//	… dispatch the input …
//	e.Settle(ctx, mk)                                     // popups it opened, returns
//	notices := e.TakeNotices()                            // into the result
//	tab = e.ActiveTab()                                   // the result's tab
type Engine interface {
	// ActiveTab returns the agent's active tab id.
	ActiveTab() string
	// Target returns the target of an open tab ("" = the active tab).
	Target(tab string) (*targets.Target, error)
	// TabOf returns the tab id of a page target, or "".
	TabOf(id target.ID) string
	// BeginAction marks the start of an input action on tab.
	BeginAction(tab string) Mark
	// Settle waits for what the action opened or closed.
	Settle(ctx context.Context, mk Mark)
	// Blocked returns DIALOG_PENDING while a JavaScript dialog waits on tab.
	Blocked(tab string) error
	// CheckRef returns TAB_SWITCHED for a ref of a tab that is no longer
	// the active one (TAB_CLOSED if it closed), and refuses a ref with no
	// tab.
	CheckRef(ref, refTab string) error
	// Dialogs returns the pending dialogs of every tab.
	Dialogs() []Dialog
	// TakeNotices returns the notices since the last call.
	TakeNotices() []Notice
	// Changed is closed at the next state change.
	Changed() <-chan struct{}
}

var _ Engine = (*Tracker)(nil)
