package tabs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/worlds"
)

// chooserEvent is a file chooser the page opened.
type chooserEvent struct {
	session *cdp.Session
	node    cdproto.BackendNodeID
	mode    string
	frame   cdproto.FrameID
}

// onFileChooser hands a file chooser to an upload that waits for it, or
// holds it as pending for the agent.
func (t *Tracker) onFileChooser(s *cdp.Session, main cdproto.FrameID, p page.EventFileChooserOpened) {
	ev := chooserEvent{session: s, node: p.BackendNodeID, mode: string(p.Mode), frame: p.FrameID}
	var tab, id string
	var waiter chan chooserEvent
	t.locked(func() {
		if t.closed {
			return
		}
		tab = t.ownerTabLocked(p.FrameID)
		if tab == "" {
			tab = t.ownerTabLocked(main)
		}
		if ws := t.chooserWaiters[tab]; len(ws) > 0 {
			waiter = ws[0]
			t.chooserWaiters[tab] = ws[1:]
			return
		}
		id = t.holdChooserLocked(s, p, ev, tab)
	})
	if waiter != nil {
		waiter <- ev // buffered
		return
	}
	if id == "" {
		return // closed
	}
	t.emit(Notice{Type: EventChooserOpened, Tab: tab, Text: textChooser(id, tab, ev.mode),
		Data: map[string]any{"id": id, "mode": ev.mode}})
}

// holdChooserLocked makes a file chooser pending for the agent and returns
// its id.
func (t *Tracker) holdChooserLocked(s *cdp.Session, p page.EventFileChooserOpened, ev chooserEvent, tab string) string {
	d := &pendingDialog{
		Dialog: Dialog{ID: t.newDialogIDLocked(DialogChooser), Kind: DialogChooser, Tab: tab, Mode: ev.mode, OpenedAt: time.Now(), stamp: t.o.Known.Now()},
		opened: time.Now(), session: s, node: p.BackendNodeID, frame: p.FrameID,
	}
	id := d.ID
	d.timer = t.after(DefaultChooserTTL, "a file chooser timeout", func() {
		t.locked(func() {
			if x := t.pending[id]; x == d {
				delete(t.pending, id)
				t.notifyLocked()
			}
		})
	})
	d.Private = t.privateNow()
	t.pending[id] = d
	t.notifyLocked()
	return id
}

// InlineFile is a file given by content (for agents on another machine).
type InlineFile struct {
	Name    string `json:"name"`
	Content []byte `json:"content"`
}

// UploadRequest uploads files into a page.
type UploadRequest struct {
	// Tab is the tab; empty means the active tab.
	Tab string
	// BackendNodeID is the element: an <input type=file>, or a control that
	// opens a file chooser (a styled button or label). The page engine
	// resolves a ref to it.
	BackendNodeID cdproto.BackendNodeID
	// Selector is a CSS selector for the element in the tab's main frame,
	// used when BackendNodeID is zero.
	Selector string
	// Click opens the chooser when the element is not a file input. The
	// page engine should pass its own click (it moves the pointer the way a
	// person does); it is the preferred path. Nil sends a plain trusted
	// click: the tab is brought to the front if hidden, the element is
	// scrolled into view, and the mouse is pressed and released at its
	// centre through the browser's input events.
	Click func(ctx context.Context) error
	// ChooserID answers a pending file chooser (c1 …) instead. With no
	// element and no ChooserID, the newest pending chooser of the tab is
	// used.
	ChooserID string
	// Paths are absolute paths of local files.
	Paths []string
	// Files are given by content (at most InlineMaxBytes in all).
	Files []InlineFile
}

// UploadedFile is one file given to the page.
type UploadedFile struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
	// Path is the file the agent named (for inline files, where its content
	// was written).
	Path string `json:"path"`
}

// UploadResult is the outcome of Upload.
type UploadResult struct {
	Uploaded []UploadedFile `json:"uploaded"`
	// Via is "input" (set on the file input directly) or "chooser" (through
	// a file chooser the page opened).
	Via string `json:"via"`
	Tab string `json:"tab"`
}

// snapshot is the private copy of an upload's files that the browser is
// given, so the files it reads are the ones that were checked, whatever
// happens to the originals later.
type snapshot struct {
	dir   string
	paths []string // the copies, for the browser
	files []UploadedFile
}

func (s *snapshot) remove() {
	if s != nil && s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

// Upload gives local files to a page without any OS file picker. Every
// file is checked against the upload policy and copied into a private
// folder before anything is sent to the browser; the browser gets the
// copies. They are removed when the tab navigates or closes, or the
// tracker closes.
func (t *Tracker) Upload(ctx context.Context, req UploadRequest) (UploadResult, error) {
	tab := req.Tab
	rec := lockedGet(t, func() *tabRec {
		if tab == "" {
			tab = t.active
		}
		return t.liveLocked(tab)
	})
	if rec == nil {
		return UploadResult{}, t.tabErr(tab)
	}
	snap, err := t.prepareFiles(req.Paths, req.Files)
	if err != nil {
		return UploadResult{}, err
	}
	kept := false
	defer func() {
		if !kept {
			snap.remove()
		}
	}()
	res := UploadResult{Uploaded: snap.files, Tab: tab}
	s := rec.tg.Session()
	paths := snap.paths

	if req.BackendNodeID == 0 && req.Selector == "" {
		d, err := t.pickChooser(tab, req.ChooserID)
		if err != nil {
			return UploadResult{}, err
		}
		res.Via = "chooser"
		if err := t.fillChooser(ctx, d, paths); err != nil {
			return UploadResult{}, err
		}
		kept = t.keepSnapshot(d.Tab, snap)
		return res, nil
	}

	node, err := t.describe(ctx, s, req)
	if err != nil {
		return UploadResult{}, err
	}
	if isFileInput(node) {
		if len(paths) > 1 && !hasAttr(node, "multiple") {
			return UploadResult{}, action.New(CodeUploadTooMany, "the file input takes one file",
				"Upload one file, or use an input that accepts several.")
		}
		res.Via = "input"
		if _, err := cdproto.Call(ctx, s, dom.SetFileInputFiles, dom.SetFileInputFilesParams{Files: paths, BackendNodeID: node.BackendNodeID}); err != nil {
			return UploadResult{}, agentErr(err, CodeElementNotFound, "setting the files failed", "Take a new snapshot and retry.")
		}
		kept = t.keepSnapshot(tab, snap)
		return res, nil
	}

	// A styled control: click it and catch the chooser it opens.
	wait := make(chan chooserEvent, 1)
	t.locked(func() { t.chooserWaiters[tab] = append(t.chooserWaiters[tab], wait) })
	defer t.locked(func() {
		t.chooserWaiters[tab] = slices.DeleteFunc(t.chooserWaiters[tab], func(c chan chooserEvent) bool { return c == wait })
	})
	click := req.Click
	if click == nil {
		click = func(ctx context.Context) error { return t.trustedClick(ctx, s, node.BackendNodeID) }
	}
	if err := click(ctx); err != nil {
		return UploadResult{}, agentErr(err, CodeElementNotFound, "clicking the upload control failed", "Take a new snapshot and retry.")
	}
	timer := time.NewTimer(t.o.ChooserWait)
	defer timer.Stop()
	var ev chooserEvent
	select {
	case ev = <-wait:
	case <-timer.C:
		return UploadResult{}, action.New(CodeUploadNoChooser, "clicking the element opened no file chooser",
			"Pass the file input itself, or the button that opens the file picker.")
	case <-ctx.Done():
		return UploadResult{}, ctxErr(ctx, "waiting for the file chooser")
	}
	if ev.node == 0 {
		return UploadResult{}, action.New(CodeUploadUnsupportedPicker,
			"the page opened a file picker that is not a file input (the File System Access API)",
			"This picker cannot be filled; look for another upload control, such as a drop zone or a plain file input.")
	}
	if len(paths) > 1 && ev.mode != string(page.FileChooserOpenedModeSelectMultiple) {
		return UploadResult{}, action.New(CodeUploadTooMany, "the file chooser takes one file", "Upload one file.")
	}
	res.Via = "chooser"
	if _, err := cdproto.Call(ctx, ev.session, dom.SetFileInputFiles, dom.SetFileInputFilesParams{Files: paths, BackendNodeID: ev.node}); err != nil {
		return UploadResult{}, agentErr(err, CodeElementNotFound, "setting the files failed", "Click the upload control again.")
	}
	kept = t.keepSnapshot(tab, snap)
	return res, nil
}

// prepareFiles checks every file, then copies them (and writes the inline
// ones) into a new private folder. Nothing is written unless every file
// passed; on any failure nothing is left behind. It makes no CDP call.
func (t *Tracker) prepareFiles(paths []string, inline []InlineFile) (*snapshot, error) {
	pol := t.o.Uploads
	n := len(paths) + len(inline)
	if n == 0 {
		return nil, action.New(CodeInvalidArgs, "no files to upload", "Pass paths (absolute file paths) or files.")
	}
	if n > pol.maxFiles() {
		return nil, action.New(CodeUploadTooMany, fmt.Sprintf("%d files given; the limit is %d", n, pol.maxFiles()),
			"Upload fewer files at once.")
	}
	var total int64
	for _, f := range inline {
		total += int64(len(f.Content))
	}
	if total > InlineMaxBytes || total > pol.maxBytes() {
		return nil, action.New(CodeUploadTooLarge, fmt.Sprintf("files given by content add up to %d bytes; the limit is %d",
			total, min(int64(InlineMaxBytes), pol.maxBytes())), "Upload smaller files, or pass a path inside an upload root.")
	}
	type openFile struct {
		f  *os.File
		cf CheckedFile
	}
	var opened []openFile
	defer func() {
		for _, o := range opened {
			o.f.Close()
		}
	}()
	for _, p := range paths {
		f, cf, err := pol.open(p)
		if err != nil {
			return nil, err
		}
		opened = append(opened, openFile{f, cf})
		total += cf.Size
		if total > pol.maxBytes() {
			return nil, action.New(CodeUploadTooLarge, fmt.Sprintf("the files add up to more than %d bytes", pol.maxBytes()),
				"Upload fewer or smaller files.")
		}
	}

	failed := func(err error) error {
		return agentErr(err, CodeUploadFailed, "copying the files for the page failed", "Check the free disk space and retry.")
	}
	base := pol.StagingDir
	if base == "" {
		base = os.TempDir()
	} else if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, failed(err)
	}
	dir, err := os.MkdirTemp(base, "upload-")
	if err != nil {
		return nil, failed(err)
	}
	snap := &snapshot{dir: dir}
	ok := false
	defer func() {
		if !ok {
			snap.remove()
		}
	}()
	remaining := pol.maxBytes()
	for _, o := range opened {
		dst, n, err := createFrom(dir, o.cf.Name, o.f, remaining)
		if errors.Is(err, errTooLarge) {
			return nil, action.New(CodeUploadTooLarge, fmt.Sprintf("the files add up to more than %d bytes", pol.maxBytes()),
				"Upload fewer or smaller files.")
		}
		if err != nil {
			return nil, failed(err)
		}
		remaining -= n
		snap.paths = append(snap.paths, dst)
		snap.files = append(snap.files, UploadedFile{Name: filepath.Base(dst), Bytes: n, Path: o.cf.Path})
	}
	for _, f := range inline {
		dst, n, err := createFrom(dir, f.Name, bytes.NewReader(f.Content), -1)
		if err != nil {
			return nil, failed(err)
		}
		snap.paths = append(snap.paths, dst)
		snap.files = append(snap.files, UploadedFile{Name: filepath.Base(dst), Bytes: n, Path: dst})
	}
	ok = true
	return snap, nil
}

// keepSnapshot keeps an upload's copies until tab navigates or closes. It
// reports false (and the caller removes them) once the tracker closed.
func (t *Tracker) keepSnapshot(tab string, snap *snapshot) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.liveLocked(tab) == nil {
		return false
	}
	t.snaps[tab] = append(t.snaps[tab], snap.dir)
	return true
}

// dropSnapshotsLocked forgets the copies of tab's uploads and returns their
// folders, for removal outside the lock.
func (t *Tracker) dropSnapshotsLocked(tab string) []string {
	dirs := t.snaps[tab]
	delete(t.snaps, tab)
	return dirs
}

func removeAll(dirs []string) {
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

func (t *Tracker) pickChooser(tab, id string) (*pendingDialog, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if id != "" {
		d := t.pending[id]
		if d == nil || d.Kind != DialogChooser {
			return nil, action.New(CodeUploadNoChooser, fmt.Sprintf("no pending file chooser %s", id), "dialog(action=list) shows what is pending.")
		}
		return d, nil
	}
	var best *pendingDialog
	for _, d := range t.pending {
		if d.Kind == DialogChooser && d.Tab == tab && (best == nil || d.opened.After(best.opened)) {
			best = d
		}
	}
	if best == nil {
		return nil, action.New(CodeUploadNoChooser, "no file chooser is open on "+tab,
			"Pass the file input or the upload button to upload into.")
	}
	return best, nil
}

// fillChooser answers a pending file chooser.
func (t *Tracker) fillChooser(ctx context.Context, d *pendingDialog, paths []string) error {
	if d.node == 0 {
		return action.New(CodeUploadUnsupportedPicker,
			"the page opened a file picker that is not a file input (the File System Access API)",
			"This picker cannot be filled; look for another upload control.")
	}
	if len(paths) > 1 && d.Mode != string(page.FileChooserOpenedModeSelectMultiple) {
		return action.New(CodeUploadTooMany, "the file chooser takes one file", "Upload one file.")
	}
	if !lockedGet(t, func() bool { return t.takeLocked(d) }) {
		return action.New(CodeUploadNoChooser, d.ID+" was already answered or expired", "Click the upload control again.")
	}
	_, err := cdproto.Call(ctx, d.session, dom.SetFileInputFiles, dom.SetFileInputFilesParams{Files: paths, BackendNodeID: d.node})
	return agentErr(err, CodeUploadNoChooser, "setting the files failed", "Click the upload control again.")
}

func (t *Tracker) answerChooser(ctx context.Context, d *pendingDialog, req DialogRequest) (DialogResult, error) {
	if req.Action != DialogAccept {
		if req.Action == DialogDismiss {
			t.locked(func() { t.takeLocked(d) })
			return DialogResult{Action: DialogDismiss}, nil
		}
		return DialogResult{}, action.New(CodeDialogKindMismatch, d.ID+" is a file chooser",
			fmt.Sprintf("dialog(action=accept, id=%s, paths=[…])", d.ID))
	}
	if len(req.Paths) == 0 {
		return DialogResult{}, action.New(CodeInvalidArgs, "no files to upload", fmt.Sprintf("dialog(action=accept, id=%s, paths=[…])", d.ID))
	}
	snap, err := t.prepareFiles(req.Paths, nil)
	if err != nil {
		return DialogResult{}, err
	}
	if err := t.fillChooser(ctx, d, snap.paths); err != nil {
		snap.remove()
		return DialogResult{}, err
	}
	if !t.keepSnapshot(d.Tab, snap) {
		snap.remove()
	}
	return DialogResult{Action: DialogAccept, Uploaded: snap.files}, nil
}

// describe returns the element an upload names.
func (t *Tracker) describe(ctx context.Context, s *cdp.Session, req UploadRequest) (*cdproto.Node, error) {
	p := dom.DescribeNodeParams{BackendNodeID: req.BackendNodeID}
	if req.BackendNodeID == 0 {
		if t.o.Worlds == nil {
			return nil, action.New(CodeInvalidArgs, "a selector needs the isolated-world registry", "Pass the element's node id.")
		}
		obj, err := t.o.Worlds.Call(ctx, s, "", `function(sel){ return document.querySelector(sel) }`, []any{req.Selector}, worlds.CallOptions{})
		if err != nil {
			return nil, agentErr(err, CodeElementNotFound, "finding the upload element failed", "Take a snapshot and pass the upload control's ref.")
		}
		if obj == nil || obj.ObjectID == "" {
			return nil, action.New(CodeElementNotFound, fmt.Sprintf("no element matches %q", req.Selector),
				"Take a snapshot and pass the upload control's ref.")
		}
		defer func() {
			rctx, cancel := t.callCtx()
			defer cancel()
			_, _ = cdproto.Call(rctx, s, runtime.ReleaseObject, runtime.ReleaseObjectParams{ObjectID: obj.ObjectID})
		}()
		p = dom.DescribeNodeParams{ObjectID: obj.ObjectID}
	}
	res, err := cdproto.Call(ctx, s, dom.DescribeNode, p)
	if err != nil {
		return nil, action.Wrap(err, CodeElementNotFound, "the upload element is gone", "Take a new snapshot and retry.")
	}
	if res.Node == nil {
		return nil, action.New(CodeElementNotFound, "the upload element is gone", "Take a new snapshot and retry.")
	}
	return res.Node, nil
}

// jsHidden reports whether the document is hidden (a background tab).
const jsHidden = `function(){ return document.visibilityState === 'hidden' }`

// trustedClick clicks an element with the browser's own input events, as
// a person's click arrives: a hidden tab is brought to the front first
// (input to a hidden tab is held, and pages can tell), the element is
// scrolled into view, and the left button is pressed and released at the
// centre of its largest box.
func (t *Tracker) trustedClick(ctx context.Context, s *cdp.Session, node cdproto.BackendNodeID) error {
	gone := func(err error) error {
		return action.Wrap(err, CodeElementNotFound, "the upload control is gone", "Take a new snapshot and retry.")
	}
	if t.o.Worlds != nil {
		var hidden bool
		if err := t.o.Worlds.CallValue(ctx, s, "", jsHidden, nil, &hidden); err == nil && hidden {
			if _, err := cdproto.Call(ctx, s, page.BringToFront, cdproto.Empty{}); err != nil {
				return agentErr(err, CodeElementNotFound, "bringing the tab to the front failed", "Switch to the tab and retry.")
			}
		}
	}
	if _, err := cdproto.Call(ctx, s, dom.ScrollIntoViewIfNeeded, dom.ScrollIntoViewIfNeededParams{BackendNodeID: node}); err != nil {
		return gone(err)
	}
	q, err := cdproto.Call(ctx, s, dom.GetContentQuads, dom.GetContentQuadsParams{BackendNodeID: node})
	if err != nil {
		return gone(err)
	}
	x, y, ok := quadCentre(q.Quads)
	if !ok {
		return action.New(CodeElementNotFound, "the upload control is not visible",
			"Pass the file input itself, or make the control visible first.")
	}
	events := []input.DispatchMouseEventParams{
		{Type: input.DispatchMouseEventTypeMouseMoved, X: x, Y: y},
		{Type: input.DispatchMouseEventTypeMousePressed, X: x, Y: y, Button: input.MouseButtonLeft, Buttons: 1, ClickCount: 1},
		{Type: input.DispatchMouseEventTypeMouseReleased, X: x, Y: y, Button: input.MouseButtonLeft, ClickCount: 1},
	}
	for i, ev := range events {
		if _, err := cdproto.Call(ctx, s, input.DispatchMouseEvent, ev); err != nil {
			if i == 1 {
				// Never leave the button held.
				rctx, cancel := t.callCtx()
				_, _ = cdproto.Call(rctx, s, input.DispatchMouseEvent, events[2])
				cancel()
			}
			return agentErr(err, CodeElementNotFound, "clicking the upload control failed", "Retry, or pass the file input itself.")
		}
	}
	return nil
}

// quadCentre returns the centre of the largest quad.
func quadCentre(quads []dom.Quad) (float64, float64, bool) {
	best, bx, by := 0.0, 0.0, 0.0
	for _, q := range quads {
		if len(q) != 8 {
			continue
		}
		// Shoelace area.
		a := 0.0
		for i := 0; i < 4; i++ {
			j := (i + 1) % 4
			a += q[2*i]*q[2*j+1] - q[2*j]*q[2*i+1]
		}
		if a < 0 {
			a = -a
		}
		a /= 2
		if a > best {
			best = a
			bx = (q[0] + q[2] + q[4] + q[6]) / 4
			by = (q[1] + q[3] + q[5] + q[7]) / 4
		}
	}
	return bx, by, best > 0
}

func isFileInput(n *cdproto.Node) bool {
	if !strings.EqualFold(n.NodeName, "INPUT") {
		return false
	}
	for i := 0; i+1 < len(n.Attributes); i += 2 {
		if strings.EqualFold(n.Attributes[i], "type") {
			return strings.EqualFold(strings.TrimSpace(n.Attributes[i+1]), "file")
		}
	}
	return false
}

func hasAttr(n *cdproto.Node, name string) bool {
	for i := 0; i+1 < len(n.Attributes); i += 2 {
		if strings.EqualFold(n.Attributes[i], name) {
			return true
		}
	}
	return false
}
