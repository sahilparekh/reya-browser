package tabs

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fedcm"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
)

// Dialog kinds.
const (
	DialogJS      = "js"
	DialogFedCM   = "fedcm"
	DialogChooser = "chooser"
)

// Dialog actions.
const (
	DialogList    = "list"
	DialogAccept  = "accept"
	DialogDismiss = "dismiss"
	DialogChoose  = "choose"
)

// Dialog is a pending dialog, as the agent sees it.
type Dialog struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Tab  string `json:"tab"`

	// JavaScript dialogs.
	Type          string `json:"type,omitempty"`
	Message       string `json:"message,omitempty"`
	DefaultPrompt string `json:"default_prompt,omitempty"`
	URL           string `json:"url,omitempty"`
	// Frames are the origins of the dialog's frame and of every frame
	// above it, innermost first (the last is the tab's page).
	Frames []string `json:"frames,omitempty"`

	// Sign-in dialogs.
	DialogType string         `json:"dialog_type,omitempty"`
	Title      string         `json:"title,omitempty"`
	Subtitle   string         `json:"subtitle,omitempty"`
	Accounts   []FedCMAccount `json:"accounts,omitempty"`

	// File choosers.
	Mode string `json:"mode,omitempty"`

	OpenedAt time.Time `json:"opened_at"`
	// Private marks a dialog that opened while a person had the session (see Options.Private).
	Private bool `json:"-"`
	// stamp is the clock's count read before what the dialog shows was judged (Options.Known).
	stamp uint64
}

// privateNow reports whether what happens now is private to a person.
func (t *Tracker) privateNow() bool { return t.o.Private != nil && t.o.Private() }

// forAgents is a dialog as agents see it: one that opened while a person had the session under
// a private pause keeps its id, kind and tab (so the page can be freed) and nothing it showed.
func (d Dialog) forAgents() Dialog {
	if !d.Private {
		return d
	}
	return Dialog{ID: d.ID, Kind: d.Kind, Tab: d.Tab, Type: d.Type, OpenedAt: d.OpenedAt, Private: true,
		Message: "(opened while a person had the session; what it showed is theirs)"}
}

// shown is forAgents, and a dialog that opened before the service learned a value it hides is
// treated the same way, whatever it showed: its id, kind and tab stay, so the page can be freed.
func (t *Tracker) shown(d Dialog) Dialog {
	if d.Private || t.o.Known.Fresh(d.stamp) {
		return d.forAgents()
	}
	return Dialog{ID: d.ID, Kind: d.Kind, Tab: d.Tab, Type: d.Type, OpenedAt: d.OpenedAt, stamp: d.stamp,
		Message: "(opened before a secret was added, changed or provided; what it showed is no longer available)"}
}

// pendingDialog is a Dialog with what is needed to answer it.
type pendingDialog struct {
	Dialog
	opened   time.Time
	session  *cdp.Session
	dialogID string                // FedCM
	node     cdproto.BackendNodeID // chooser
	frame    cdproto.FrameID
	timer    *time.Timer
}

// newDialogIDLocked returns the next id for a kind: j1, f1, c1 …
func (t *Tracker) newDialogIDLocked(kind string) string {
	prefix := map[string]string{DialogJS: "j", DialogFedCM: "f", DialogChooser: "c"}[kind]
	t.dialogSeq[prefix]++
	return fmt.Sprintf("%s%d", prefix, t.dialogSeq[prefix])
}

// onDialogOpening applies the dialog policy, or holds the dialog for the
// agent. Answers are sent from the worker, never from the dispatcher.
func (t *Tracker) onDialogOpening(s *cdp.Session, main cdproto.FrameID, p page.EventJavascriptDialogOpening) {
	typ := string(p.Type)
	var policy, tab string
	var d *pendingDialog
	var out []Notice
	t.locked(func() {
		policy = t.o.Dialogs.forType(typ)
		if t.closed {
			return
		}
		tab = t.ownerTabLocked(p.FrameID)
		if tab == "" {
			tab = t.ownerTabLocked(main)
		}
		frame := p.FrameID
		if frame == "" {
			frame = main
		}
		chain := t.frameChainLocked(frame, p.URL, tab)
		st := t.o.Known.Now() // read before the dialog's text is judged
		d = &pendingDialog{
			Dialog: Dialog{Kind: DialogJS, Tab: tab, Type: typ, Message: t.o.MaskAt(tab, p.URL, chain[1:], p.Message),
				DefaultPrompt: t.o.MaskAt(tab, p.URL, chain[1:], p.DefaultPrompt), URL: p.URL, OpenedAt: time.Now(), stamp: st},
			opened: time.Now(), session: s, frame: frame,
		}
		d.Frames = chain
		if policy == PolicyAsk {
			out = t.holdDialogLocked(d, "")
			t.recordLocked(out)
		}
	})
	if d == nil {
		return // closed
	}
	if policy == PolicyAsk {
		t.publishAll(out)
		return
	}
	t.do(func() {
		prm := page.HandleJavaScriptDialogParams{Accept: policy == PolicyAccept}
		if prm.Accept && typ == "prompt" {
			prm.PromptText = p.DefaultPrompt
		}
		var err error
		for range 2 { // one retry
			ctx, cancel := t.callCtx()
			_, err = cdproto.Call(ctx, s, page.HandleJavaScriptDialog, prm)
			cancel()
			if err == nil || s.Err() != nil || t.ctx.Err() != nil {
				break
			}
		}
		if err == nil {
			t.emit(Notice{Type: EventDialogAuto, Tab: tab, Text: textDialogAuto(typ, tab, policy, d.Message),
				Data: map[string]any{"type": typ, "message": d.Message, "action": policy}, stamp: d.stamp})
			return
		}
		if s.Err() != nil {
			return // the page is gone, and its dialog with it
		}
		// Not answered: the agent has to.
		t.log.Warn("tabs: answering a dialog by policy failed", "type", typ, "err", err)
		var out []Notice
		t.locked(func() {
			if !t.closed {
				out = t.holdDialogLocked(d, policy)
				t.recordLocked(out)
			}
		})
		t.publishAll(out)
	})
}

// holdDialogLocked makes d pending for the agent and returns its notice.
// failed is the policy answer that could not be sent, if any.
func (t *Tracker) holdDialogLocked(d *pendingDialog, failed string) []Notice {
	d.ID = t.newDialogIDLocked(DialogJS)
	id := d.ID
	d.timer = t.after(t.o.Dialogs.askTimeout(), "a dialog timeout", func() { t.dialogTimedOut(id) })
	d.Private = t.privateNow()
	t.pending[id] = d
	t.notifyLocked()
	text := textDialogOpened(id, d.Type, d.Tab, d.Message)
	data := map[string]any{"id": id, "type": d.Type, "message": d.Message, "default_prompt": d.DefaultPrompt}
	if failed != "" {
		text = fmt.Sprintf("answering %s automatically (%s) failed; ", d.Type, failed) + text
		data["auto_failed"] = failed
	}
	return []Notice{{Type: EventDialogOpened, Tab: d.Tab, Text: text, Data: data, stamp: d.stamp}}
}

// closeAnswer returns the call that releases a pending dialog when the
// tracker closes, or nil: a JavaScript dialog is dismissed, a sign-in
// dialog closed. A file chooser needs nothing.
func closeAnswer(d *pendingDialog) func(context.Context) {
	s := d.session
	if s == nil || s.Err() != nil {
		return nil
	}
	switch d.Kind {
	case DialogJS:
		return func(ctx context.Context) {
			_, _ = cdproto.Call(ctx, s, page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{Accept: false})
		}
	case DialogFedCM:
		dialogID := d.dialogID
		return func(ctx context.Context) {
			no := false
			_, _ = cdproto.Call(ctx, s, fedcm.DismissDialog, fedcm.DismissDialogParams{DialogID: dialogID, TriggerCooldown: &no})
		}
	}
	return nil
}

// dialogTimedOut dismisses a dialog nobody answered.
func (t *Tracker) dialogTimedOut(id string) {
	d := lockedGet(t, func() *pendingDialog {
		d := t.pending[id]
		if d == nil || t.closed {
			return nil
		}
		delete(t.pending, id)
		t.notifyLocked()
		return d
	})
	if d == nil {
		return
	}
	t.do(func() {
		ctx, cancel := t.callCtx()
		defer cancel()
		if _, err := cdproto.Call(ctx, d.session, page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{Accept: false}); err != nil {
			t.log.Warn("tabs: dismissing an unanswered dialog failed", "id", id, "err", err)
		}
		t.emit(Notice{Type: EventDialogTimedOut, Tab: d.Tab, Text: textDialogTimedOut(id, d.Type, d.Tab),
			Data: map[string]any{"id": id, "type": d.Type, "action": PolicyDismiss}})
	})
}

func (t *Tracker) onDialogClosed(s *cdp.Session, p page.EventJavascriptDialogClosed) {
	d := lockedGet(t, func() *pendingDialog {
		for _, d := range t.pending {
			if d.Kind == DialogJS && d.session == s {
				if d.timer != nil {
					d.timer.Stop()
				}
				delete(t.pending, d.ID)
				t.notifyLocked()
				return d
			}
		}
		return nil
	})
	if d == nil {
		return
	}
	st := t.o.Known.Now() // read before the page's input is judged
	t.emit(Notice{Type: EventDialogClosed, Tab: d.Tab,
		Text: fmt.Sprintf("%s %s on %s was closed by the page", d.ID, d.Type, d.Tab),
		Data: map[string]any{"id": d.ID, "type": d.Type, "result": p.Result, "user_input": t.o.MaskAt(d.Tab, d.URL, framesAbove(d.Frames), p.UserInput)}, stamp: st})
}

// SetDialogPolicy changes the JavaScript dialog policy for dialogs that
// open from now on (pending ones keep waiting, each with its own timeout).
func (t *Tracker) SetDialogPolicy(p DialogPolicy) {
	t.locked(func() { t.o.Dialogs = p })
}

// DialogPolicy returns the JavaScript dialog policy in force.
func (t *Tracker) DialogPolicy() DialogPolicy {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.o.Dialogs
}

// PendingDialog returns the pending dialog with id: its Tab is the tab it
// belongs to, and for a JavaScript dialog Frames lists the frames it came
// from.
func (t *Tracker) PendingDialog(id string) (Dialog, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if d := t.pending[id]; d != nil {
		return d.Dialog, true
	}
	return Dialog{}, false
}

type dialogKey struct{}

// DialogFromContext returns the dialog an Options.ResolveText call answers
// (its id, tab, URL and frames), from the call's context.
func DialogFromContext(ctx context.Context) (Dialog, bool) {
	d, ok := ctx.Value(dialogKey{}).(Dialog)
	return d, ok
}

// Dialogs returns the pending dialogs, oldest first.
func (t *Tracker) Dialogs() []Dialog {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dialogsLocked("")
}

func (t *Tracker) dialogsLocked(tab string) []Dialog {
	out := make([]Dialog, 0, len(t.pending))
	for _, d := range t.pending {
		if tab == "" || d.Tab == tab {
			out = append(out, d.Dialog)
		}
	}
	slices.SortFunc(out, func(a, b Dialog) int { return a.OpenedAt.Compare(b.OpenedAt) })
	return out
}

// Blocked returns a DIALOG_PENDING error when a JavaScript dialog holds tab
// (the active tab if empty), so input and navigation on it fail fast.
// Snapshots, screenshots, tabs and dialog calls still work.
func (t *Tracker) Blocked(tab string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tab == "" {
		tab = t.active
	}
	for _, d := range t.dialogsLocked(tab) {
		if d.Kind == DialogJS {
			d = t.shown(d)
			return action.New(CodeDialogPending,
				fmt.Sprintf("%s is blocked by %s %s %s", tab, d.Type, d.ID, quote(clip(d.Message, 80))),
				fmt.Sprintf("dialog(action=accept|dismiss, id=%s)", d.ID))
		}
	}
	return nil
}

// DialogRequest is a `dialog` tool call.
type DialogRequest struct {
	Action string `json:"action"`
	// ID picks the dialog; empty means the newest JavaScript dialog of the
	// active tab. Sign-in dialogs, file choosers and dialogs of other tabs
	// need their id.
	ID string `json:"id,omitempty"`
	// Kind narrows the default pick: js, fedcm or chooser.
	Kind string `json:"kind,omitempty"`
	// Text answers a prompt (placeholders are expanded by ResolveText).
	Text *string `json:"text,omitempty"`
	// Account picks a sign-in account: an index, an email or an account id.
	Account string `json:"account,omitempty"`
	// Paths answers a file chooser.
	Paths []string `json:"paths,omitempty"`
}

// DialogResult is the answer to a `dialog` call.
type DialogResult struct {
	// Pending lists the dialogs (list).
	Pending []Dialog `json:"pending,omitempty"`
	// Answered is the dialog that was answered.
	Answered *Dialog `json:"answered,omitempty"`
	// Action is what was done: accept, dismiss, choose, or "none" for a
	// dialog the browser finishes by itself.
	Action string `json:"action,omitempty"`
	// Account is the chosen sign-in account.
	Account *FedCMAccount `json:"account,omitempty"`
	// Uploaded lists files given to a file chooser.
	Uploaded []UploadedFile `json:"uploaded,omitempty"`
	// Tab is the agent's active tab afterwards.
	Tab string `json:"tab"`
}

// HandleDialog runs a `dialog` tool call.
func (t *Tracker) HandleDialog(ctx context.Context, req DialogRequest) (DialogResult, error) {
	switch req.Action {
	case "", DialogList:
		t.mu.Lock()
		defer t.mu.Unlock()
		ds := t.dialogsLocked("")
		for i := range ds {
			ds[i] = t.shown(ds[i])
		}
		return DialogResult{Pending: ds, Tab: t.active}, nil
	case DialogAccept, DialogDismiss, DialogChoose:
	default:
		return DialogResult{}, action.New(CodeInvalidArgs, fmt.Sprintf("unknown dialog action %q", req.Action),
			"Use list, accept, dismiss or choose.")
	}
	d, err := t.pickDialog(req.ID, req.Kind)
	if err != nil {
		return DialogResult{}, err
	}
	// A sign-in dialog from before the service learned a value is only dismissed: choosing in it
	// goes by the accounts it listed, and those are no longer shown (Options.Known).
	if d.Kind == DialogFedCM && req.Action != DialogDismiss && !lockedGet(t, func() bool { return d.Private || t.o.Known.Fresh(d.stamp) }) {
		return DialogResult{}, action.New(CodeFedCMChooseAccount,
			fmt.Sprintf("%s opened before a secret was added, changed or provided, and what it showed is no longer available", d.ID),
			fmt.Sprintf("dialog(action=dismiss, id=%s), then let the page ask again.", d.ID))
	}
	var res DialogResult
	switch d.Kind {
	case DialogJS:
		res, err = t.answerJS(ctx, d, req)
	case DialogFedCM:
		res, err = t.answerFedCM(ctx, d, req)
	case DialogChooser:
		res, err = t.answerChooser(ctx, d, req)
	}
	if err != nil {
		return DialogResult{}, err
	}
	answered := t.shown(d.Dialog)
	res.Answered = &answered
	res.Tab = lockedGet(t, func() string { return t.active })
	return res, nil
}

// pickDialog finds the dialog a call is about. Without an id only a
// JavaScript dialog of the active tab is picked (the newest): a sign-in
// dialog, a file chooser or a dialog of another tab is answered only by id.
func (t *Tracker) pickDialog(id, kind string) (*pendingDialog, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if kind != "" && kind != DialogJS && kind != DialogFedCM && kind != DialogChooser {
		return nil, action.New(CodeNoDialog, fmt.Sprintf("no %s dialog is pending", kind),
			"Only JavaScript dialogs, sign-in dialogs and file choosers are handled here; dialog(action=list) shows what is pending.")
	}
	if id != "" {
		d := t.pending[id]
		if d == nil {
			return nil, action.New(CodeNoDialog, fmt.Sprintf("no pending dialog %s", id), t.noDialogHint())
		}
		if kind != "" && d.Kind != kind {
			return nil, action.New(CodeDialogKindMismatch, fmt.Sprintf("%s is a %s dialog, not %s", id, d.Kind, kind),
				"Leave kind out, or pass the id of a dialog of that kind.")
		}
		return d, nil
	}
	if kind == DialogFedCM || kind == DialogChooser {
		return nil, action.New(CodeInvalidArgs, fmt.Sprintf("a %s dialog is answered by its id", kind), t.noDialogHint())
	}
	var best *pendingDialog
	for _, d := range t.pending {
		if d.Kind == DialogJS && d.Tab == t.active && (best == nil || d.opened.After(best.opened)) {
			best = d
		}
	}
	if best != nil {
		return best, nil
	}
	if len(t.pending) > 0 {
		return nil, action.New(CodeNoDialog, "no JavaScript dialog is pending on "+t.active+", the tab you are on",
			t.noDialogHint()+" Pass the id of the one to answer.")
	}
	return nil, action.New(CodeNoDialog, "no dialog is pending", t.noDialogHint())
}

func (t *Tracker) noDialogHint() string {
	if len(t.pending) == 0 {
		return "Nothing waits for an answer; take a snapshot to see the page."
	}
	ids := make([]string, 0, len(t.pending))
	for id := range t.pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return "Pending: " + strings.Join(ids, ", ") + "; dialog(action=list) shows them."
}

// takeLocked removes d from the pending set; false when someone else
// answered it first.
func (t *Tracker) takeLocked(d *pendingDialog) bool {
	if t.pending[d.ID] != d {
		return false
	}
	if d.timer != nil {
		d.timer.Stop()
	}
	delete(t.pending, d.ID)
	t.notifyLocked()
	return true
}

// restoreLocked puts back a dialog whose answer failed.
func (t *Tracker) restoreLocked(d *pendingDialog) {
	if _, ok := t.pending[d.ID]; !ok {
		d.Private = t.privateNow()
		t.pending[d.ID] = d
		t.notifyLocked()
	}
}

func (t *Tracker) answerJS(ctx context.Context, d *pendingDialog, req DialogRequest) (DialogResult, error) {
	if req.Action == DialogChoose {
		return DialogResult{}, action.New(CodeDialogKindMismatch, fmt.Sprintf("%s is a %s, not a sign-in dialog", d.ID, d.Type),
			fmt.Sprintf("dialog(action=accept|dismiss, id=%s)", d.ID))
	}
	accept := req.Action == DialogAccept
	p := page.HandleJavaScriptDialogParams{Accept: accept}
	if req.Text != nil {
		if d.Type != "prompt" {
			return DialogResult{}, action.New(CodeDialogKindMismatch, fmt.Sprintf("%s is a %s; only a prompt takes text", d.ID, d.Type),
				"Leave text out.")
		}
		text := *req.Text
		if strings.Contains(text, "<secret>") {
			if t.o.ResolveText == nil {
				return DialogResult{}, action.New(CodeSecretRefused, "secrets cannot be used in this session's dialogs",
					"Type the text without a <secret> placeholder, or ask the user to set up the vault.")
			}
			resolved, err := t.o.ResolveText(context.WithValue(ctx, dialogKey{}, d.Dialog), slices.Clone(d.Frames), text)
			if err != nil {
				if action.CodeOf(err) == "" {
					return DialogResult{}, action.Wrap(err, CodeSecretRefused, "the secret cannot be used on this page", "Check the secret's allowed domains.")
				}
				return DialogResult{}, err
			}
			text = resolved
		}
		p.PromptText = text
	} else if accept && d.Type == "prompt" {
		p.PromptText = d.DefaultPrompt
	}
	if !lockedGet(t, func() bool { return t.takeLocked(d) }) {
		return DialogResult{}, action.New(CodeNoDialog, d.ID+" was already answered or closed", "dialog(action=list) shows what is pending.")
	}
	if _, err := cdproto.Call(ctx, d.session, page.HandleJavaScriptDialog, p); err != nil {
		if d.session.Err() == nil {
			t.locked(func() { t.restoreLocked(d) })
		}
		return DialogResult{}, agentErr(err, CodeNoDialog, "answering "+d.ID+" failed", "dialog(action=list) shows whether it is still pending.")
	}
	return DialogResult{Action: req.Action}, nil
}

// framesAbove returns the frames above the first of a dialog's frame chain.
func framesAbove(chain []string) []string {
	if len(chain) < 2 {
		return nil
	}
	return chain[1:]
}
