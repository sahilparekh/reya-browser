package tabs

import (
	"context"
	"log/slog"
	"time"

	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// Timing defaults.
const (
	DefaultSettleWindow  = 150 * time.Millisecond
	DefaultPopupLoadWait = 5 * time.Second
	DefaultReturnWait    = 3 * time.Second
	DefaultGestureWindow = 1500 * time.Millisecond
	DefaultBlockedAfter  = 2 * time.Second
	DefaultAskTimeout    = 120 * time.Second
	DefaultChooserTTL    = 120 * time.Second
	DefaultChooserWait   = 3 * time.Second
)

// Dialog answers in a DialogPolicy.
const (
	PolicyAccept  = "accept"
	PolicyDismiss = "dismiss"
	PolicyAsk     = "ask"
)

// DialogPolicy says what happens to each kind of JavaScript dialog. Empty
// fields take the defaults: alert and beforeunload are accepted, confirm and
// prompt wait for the agent.
type DialogPolicy struct {
	Alert        string
	Confirm      string
	Prompt       string
	BeforeUnload string
	// AskTimeout is how long a dialog waits for the agent before it is
	// dismissed. Zero means DefaultAskTimeout.
	AskTimeout time.Duration
}

func (p DialogPolicy) forType(typ string) string {
	pick := func(v, def string) string {
		switch v {
		case PolicyAccept, PolicyDismiss, PolicyAsk:
			return v
		}
		return def
	}
	switch typ {
	case "alert":
		return pick(p.Alert, PolicyAccept)
	case "confirm":
		return pick(p.Confirm, PolicyAsk)
	case "prompt":
		return pick(p.Prompt, PolicyAsk)
	case "beforeunload":
		return pick(p.BeforeUnload, PolicyAccept)
	}
	return PolicyAsk
}

func (p DialogPolicy) askTimeout() time.Duration {
	if p.AskTimeout <= 0 {
		return DefaultAskTimeout
	}
	return p.AskTimeout
}

// FedCMOptions configures the browser's federated sign-in dialogs.
type FedCMOptions struct {
	// Disabled leaves the FedCm domain off: sign-in dialogs then cannot be
	// seen or answered.
	Disabled bool
	// AutoSelect chooses an account without asking, for one site and one
	// identity provider. Each key is the site's origin and the provider's
	// host, separated by a space ("https://app.example idp.example"); the
	// value is the account's email or account id, which must be an account
	// of that provider. A person sets it, never an agent. Keys without a
	// site are ignored.
	AutoSelect map[string]string
	// NoRejectionDelay makes a dismissed dialog reject the page's promise at
	// once (tests only; production keeps the privacy delay).
	NoRejectionDelay bool
	// ResetCooldown clears the browser's embargo after earlier dismissals,
	// once, when the first tab is prepared (for persistent profiles).
	ResetCooldown bool
}

// TextResolver expands placeholders such as <secret>NAME</secret> in text
// an agent typed into a prompt dialog. frames are the origins of the
// dialog's frame and of every frame above it, innermost first (the last is
// the tab's page); a secret should be refused unless every one of them may
// receive it. An error refuses the answer; it should carry an action.Error
// code.
type TextResolver func(ctx context.Context, frames []string, text string) (string, error)

// Options configures a Tracker.
type Options struct {
	// Session labels published events.
	Session string
	// Private, if set, reports whether what happens now is private to a person (a private
	// pause): downloads and dialogs that start then are marked, and agents' lists leave them
	// out (dialogs are listed without their text, so the page can still be freed).
	Private func() bool
	// Known, if set, counts the changes to the set of values the service hides (package
	// epoch). Notices, dialogs and downloads are stamped with the count read before their text
	// was put to MaskTab or MaskAt, and one whose stamp is no longer fresh is kept from agents,
	// whatever it holds: notices and downloads are left out, and a dialog is listed without
	// what it showed, so the page can still be freed. Nil keeps nothing back.
	Known *epoch.Clock
	// Opening, if set, is called when a tab is about to be opened for a call (Open), with
	// the call's context, and returns what to call once the tab is open and has loaded the
	// address the call gave. It lets the caller count the tab's first document from when the
	// call began.
	Opening func(ctx context.Context) (opened func())
	// Bus, if set, receives every event as it happens.
	Bus events.Bus
	// Worlds runs our page scripts in isolated worlds. Needed for uploads
	// by selector and for the default click that opens a file chooser.
	Worlds *worlds.Registry
	// NoFollow starts with popup follow mode off.
	NoFollow bool
	// OwnWindow gives the session a browser window of its own: Start opens
	// the session's first tab in a new window (tabs that were already open
	// stay listed but are not used), and an agent tab opened when none of
	// the session's own tabs is left opens a new window too. Other agent
	// tabs open where the browser puts new tabs (its last active window,
	// normally the session's). Set it for a browser the session shares,
	// such as one it attached to; a browser launched for the session
	// already gives it a window of its own.
	//
	// With Headless set, the session's tabs open in the browser's existing
	// window instead (the tabs already open stay there, in the background):
	// no person shares a headless browser, and a second window can hide the
	// session's tab for good. A headless browser places a new window over the
	// last one, offset only where the screen leaves room, so a window that
	// fills the screen's available area gets exactly the bounds of the one
	// already there. The browser then counts the new window as covered (seen
	// on macOS): its shown tab reads document.visibilityState "hidden" while
	// it has the focus, draws nothing, holds pointer input, and neither
	// Target.activateTarget nor Page.bringToFront changes that.
	OwnWindow bool
	// Headless says the browser draws no windows. There, a tab created
	// without focus stays hidden: the page reads document.visibilityState
	// "hidden" and a zero window.outerWidth/outerHeight from its first
	// script on, so tabs the agent opens to work in are created focused
	// (which moves no window of a person's).
	Headless bool
	// SettleWindow is how long Settle waits for a popup after an action.
	SettleWindow time.Duration
	// PopupLoadWait bounds how long Settle waits for a popup's first page.
	PopupLoadWait time.Duration
	// ReturnWait bounds how long, after a followed popup closed, the opener
	// may take to finish the navigation the popup caused.
	ReturnWait time.Duration
	// GestureWindow: a tab with no opener created this soon after an
	// agent action is taken to be opened by it; several tabs from one
	// opener within it count as one burst.
	GestureWindow time.Duration
	// BlockedAfter: a window.open with no new tab after this long is
	// reported as blocked.
	BlockedAfter time.Duration
	// ChooserWait bounds how long an upload through a styled control waits
	// for the file chooser its click opens.
	ChooserWait time.Duration
	// Dialogs is the JavaScript dialog policy.
	Dialogs DialogPolicy
	// FedCM configures sign-in dialogs.
	FedCM FedCMOptions
	// Uploads is the upload path policy. Its DownloadDir defaults to
	// DownloadDir below.
	Uploads UploadPolicy
	// DownloadDir is the session's own download directory. Empty turns
	// download handling off (the browser's own behavior stays).
	DownloadDir string
	// ResolveText expands placeholders in prompt answers. Nil refuses text
	// that contains a placeholder.
	ResolveText TextResolver
	// Mask, if set, is applied to page text in notices (dialog messages,
	// prompt input).
	Mask func(string) string
	// MaskTab, if set, is used in place of Mask for text that comes from one tab (an address, a
	// title, a dialog's message): the tab is given so that the caller can treat a value found
	// outside its secret's own sites differently. It is called with the tracker's lock held and
	// must not block or call the tracker.
	MaskTab func(tab, s string) string
	// MaskAt, if set, is MaskTab for text whose document is known: at is its address (the
	// frame that opened a dialog, the address a tab is at when that address is the text), and
	// above are the origins of the frames that hold that document's frame, innermost first
	// ("null" for one that has none). What a document shows is its own to write, or the words
	// of a document that sent its frame there, so the caller may treat a value found in it by
	// whose document it is. Like MaskTab it is called with the tracker's lock held. Nil means
	// MaskTab.
	MaskAt func(tab, at string, above []string, s string) string
	// OnFrame, if set, is told of every document a frame commits: a tab's
	// own page, a frame inside it, a cross-site frame under it, and a page
	// prerendered for it. tab is the tab the frame belongs to ("" when that
	// cannot be told); url is the frame's address. It is called outside the
	// tracker's lock, on the goroutine that delivered the event, and must
	// not block for long.
	OnFrame func(tab, url string)
	// Logger receives diagnostics. Nil discards them.
	Logger *slog.Logger
}

func (o *Options) defaults() {
	if o.SettleWindow <= 0 {
		o.SettleWindow = DefaultSettleWindow
	}
	if o.PopupLoadWait <= 0 {
		o.PopupLoadWait = DefaultPopupLoadWait
	}
	if o.ReturnWait <= 0 {
		o.ReturnWait = DefaultReturnWait
	}
	if o.GestureWindow <= 0 {
		o.GestureWindow = DefaultGestureWindow
	}
	if o.BlockedAfter <= 0 {
		o.BlockedAfter = DefaultBlockedAfter
	}
	if o.ChooserWait <= 0 {
		o.ChooserWait = DefaultChooserWait
	}
	if o.Uploads.DownloadDir == "" {
		o.Uploads.DownloadDir = o.DownloadDir
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.MaskTab == nil {
		m := o.Mask
		o.MaskTab = func(_, s string) string {
			if m == nil {
				return s
			}
			return m(s)
		}
	}
	if o.MaskAt == nil {
		mt := o.MaskTab
		o.MaskAt = func(tab, _ string, _ []string, s string) string { return mt(tab, s) }
	}
	if o.Mask == nil {
		o.Mask = func(s string) string { return s }
	}
}
