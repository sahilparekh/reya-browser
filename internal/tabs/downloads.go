package tabs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chromedp/cdproto/browser"
	cdproto "github.com/chromedp/cdproto/cdp"
	jsonv2 "github.com/chromedp/cdproto/cdp/jsonv2"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/osperm"
)

// Download states.
const (
	DownloadInProgress = "in_progress"
	DownloadCompleted  = "completed"
	DownloadCanceled   = "canceled"
	DownloadFailed     = "failed"
)

// DefaultDownloadWait is how long WaitDownloads waits by default.
const DefaultDownloadWait = 30 * time.Second

// Download is one download of the session.
type Download struct {
	ID    string `json:"id"`
	Tab   string `json:"tab,omitempty"`
	URL   string `json:"url"`
	Name  string `json:"name"`
	Path  string `json:"path,omitempty"`
	State string `json:"state"`
	Bytes int64  `json:"bytes"`
	Total int64  `json:"total,omitempty"`
	// Source is "download" (the only source so far).
	Source    string     `json:"source"`
	StartedAt time.Time  `json:"started_at"`
	DoneAt    *time.Time `json:"done_at,omitempty"`
	Error     string     `json:"error,omitempty"`
	// Private marks a download that started while a person had the session under a private
	// pause: agents' lists, gets and waits leave it out.
	Private bool `json:"-"`
}

type dlRec struct {
	Download
	guid      string
	suggested string
	// reserved is the name promised at the start: downloads get names in
	// the order they started, whatever order they finish in.
	reserved  string
	finishing bool
	claimed   bool
	// stamp is the clock's count when the download began (Options.Known).
	stamp uint64
}

type downloadState struct {
	dir      string // resolved download directory; "" = off
	recs     []*dlRec
	byGUID   map[string]*dlRec
	reserved map[string]*dlRec // names promised to running downloads
	seq      int
}

func (d *downloadState) init() {
	d.byGUID = map[string]*dlRec{}
	d.reserved = map[string]*dlRec{}
}

// release gives up r's promised name.
func (d *downloadState) release(r *dlRec) {
	if r.reserved != "" && d.reserved[r.reserved] == r {
		delete(d.reserved, r.reserved)
	}
}

// othersSkip returns a test for names promised to downloads other than r,
// fixed at the time of the call.
func (d *downloadState) othersSkip(r *dlRec) func(string) bool {
	taken := map[string]bool{}
	for n, o := range d.reserved {
		if o != r {
			taken[n] = true
		}
	}
	return func(n string) bool { return taken[n] }
}

// startDownloads creates the session's download folder and tells the
// browser to save every download there under its guid, with events.
func (t *Tracker) startDownloads(ctx context.Context) error {
	if t.o.DownloadDir == "" {
		return nil
	}
	dir, err := prepareDownloadDir(t.o.DownloadDir)
	if err != nil {
		return err
	}
	t.locked(func() { t.dl.dir = dir })
	return t.ApplyDownloadBehavior(ctx)
}

// prepareDownloadDir creates the session's download folder (mode 0700),
// or checks an existing one: it must be a directory of this user, not a
// link, and is set to 0700. It returns the folder's real path.
func prepareDownloadDir(path string) (string, error) {
	bad := func(why string) error {
		return action.New(CodeDownloadDirInvalid, fmt.Sprintf("the download folder %s %s", path, why),
			"Give the session a download folder of its own.")
	}
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(path, 0o700); err != nil {
			return "", action.Wrap(err, CodeDownloadDirInvalid, "the download folder cannot be created: "+err.Error(), "Check the path and its permissions.")
		}
		if fi, err = os.Lstat(path); err != nil {
			return "", bad("cannot be read")
		}
	case err != nil:
		return "", bad("cannot be read")
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return "", bad("is a symbolic link")
	}
	if !fi.IsDir() {
		return "", bad("is not a directory")
	}
	if osperm.OwnedByOther(path, fi) {
		return "", bad("belongs to another user")
	}
	if osperm.NeedsRestrict(path, fi, 0o700) {
		if err := osperm.Restrict(path, 0o700); err != nil {
			return "", bad("cannot be made private")
		}
	}
	dir, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", bad("cannot be read")
	}
	return dir, nil
}

// ApplyDownloadBehavior (re)sends the download settings on the browser
// session. The browser forgets them when the connection that set them
// closes, so call it again after a reconnect.
func (t *Tracker) ApplyDownloadBehavior(ctx context.Context) error {
	dir := lockedGet(t, func() string { return t.dl.dir })
	if dir == "" {
		return nil
	}
	yes := true
	_, err := cdproto.Call(ctx, t.conn.Browser(), browser.SetDownloadBehavior, browser.SetDownloadBehaviorParams{
		Behavior: browser.SetDownloadBehaviorBehaviorAllowAndName, DownloadPath: dir, EventsEnabled: &yes,
	})
	return agentErr(err, CodeDownloadsOff, "setting up downloads failed", "Retry; the browser may be restarting.")
}

func (t *Tracker) onDownloadWillBegin(raw jsonv2.Value) {
	p, ok := decode[browser.EventDownloadWillBegin](raw)
	if !ok || p.GUID == "" {
		return
	}
	r := lockedGet(t, func() *dlRec { return t.downloadBeganLocked(p) })
	if r == nil {
		return
	}
	// Report a start only for downloads that take a while.
	t.after(t.o.SettleWindow, "a download notice", func() {
		var running bool
		var id, nm, tb string
		t.locked(func() {
			running = r.State == DownloadInProgress && !r.finishing && !t.closed
			id, nm, tb = r.ID, r.Name, r.Tab
		})
		if running {
			nm, u := t.o.MaskTab(tb, nm), t.o.MaskTab(tb, p.URL)
			t.emit(Notice{Type: EventDownloadStarted, Tab: tb, Text: textDownloadStarted(id, nm, tb),
				Data: map[string]any{"id": id, "name": nm, "url": u}, stamp: r.stamp})
		}
	})
}

// downloadBeganLocked records a download that began, or returns nil when
// it is not one to track.
func (t *Tracker) downloadBeganLocked(p browser.EventDownloadWillBegin) *dlRec {
	if t.closed || t.dl.dir == "" || t.dl.byGUID[p.GUID] != nil {
		return nil
	}
	t.dl.seq++
	st := t.o.Known.Now() // read before the page's name for the file is used
	tab := t.ownerTabLocked(p.FrameID)
	name := SafeName(suggestedName(p.SuggestedFilename, p.URL))
	// Promise the first free name now, in start order.
	reserved := freeName(t.dl.dir, name, func(n string) bool { return t.dl.reserved[n] != nil })
	r := &dlRec{Download: Download{ID: fmt.Sprintf("dl%d", t.dl.seq), Tab: tab, URL: p.URL, Name: reserved,
		State: DownloadInProgress, Source: "download", StartedAt: time.Now(), Private: t.privateNow()},
		guid: p.GUID, suggested: name, reserved: reserved, stamp: st}
	t.dl.reserved[reserved] = r
	t.dl.recs = append(t.dl.recs, r)
	t.dl.byGUID[p.GUID] = r
	if rec := t.tabs[tab]; rec != nil {
		rec.downloads = append(rec.downloads, r.ID)
	}
	t.notifyLocked()
	return r
}

// suggestedName picks a name from the browser's suggestion or the URL.
func suggestedName(suggested, u string) string {
	if strings.TrimSpace(suggested) != "" {
		return suggested
	}
	if p, err := url.Parse(u); err == nil {
		if b := path.Base(p.Path); b != "/" && b != "." {
			return b
		}
	}
	return fallbackName
}

func (t *Tracker) onDownloadProgress(raw jsonv2.Value) {
	p, ok := decode[browser.EventDownloadProgress](raw)
	if !ok {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.dl.byGUID[p.GUID]
	if r == nil || t.closed || r.finishing || r.State != DownloadInProgress {
		return
	}
	r.Bytes, r.Total = int64(p.ReceivedBytes), int64(p.TotalBytes)
	dir := t.dl.dir
	switch p.State {
	case browser.DownloadProgressStateCompleted:
		skip := t.dl.othersSkip(r)
		r.finishing = t.goLocked(func() { t.finishDownload(r, dir, p.FilePath, skip) })
	case browser.DownloadProgressStateCanceled:
		r.finishing = t.goLocked(func() { t.cancelDownload(r, dir) })
	}
	t.notifyLocked()
}

// guidPath returns where the browser saved a download: its reported path
// if that is a file directly inside dir, else dir/guid.
func guidPath(dir, guid, reported string) (string, bool) {
	if strings.ContainsAny(guid, `/\`) || guid == "" || guid == "." || guid == ".." {
		return "", false
	}
	if reported != "" {
		if real, err := filepath.EvalSymlinks(reported); err == nil && filepath.Dir(real) == dir {
			return real, true
		}
	}
	return filepath.Join(dir, guid), true
}

// finishDownload gives a completed download its final, safe name. Any
// failure, a panic included, makes it a failed download.
func (t *Tracker) finishDownload(r *dlRec, dir, reported string, skip func(string) bool) {
	var final string
	var err error
	defer func() {
		if p := recover(); p != nil {
			t.recoverInto(p, "saving a download")
			t.endDownload(r, "", fmt.Errorf("internal error: %v", p))
		}
	}()
	src, ok := guidPath(dir, r.guid, reported)
	if !ok {
		err = errors.New("the browser reported an unusable download id")
	} else {
		// The promised name, unless something else took it meanwhile.
		final, err = claimName(dir, r.reserved, src, func(n string) bool { return n != r.reserved })
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			final, err = claimName(dir, r.suggested, src, skip)
		}
	}
	if err == nil {
		// Downloads are data: never executable.
		_ = os.Chmod(final, 0o600)
	}
	t.endDownload(r, final, err)
}

// endDownload records how a download ended and reports it.
func (t *Tracker) endDownload(r *dlRec, final string, err error) {
	now := time.Now()
	var d Download
	ended := lockedGet(t, func() bool {
		if !r.finishing {
			return false // already ended
		}
		t.endDownloadLocked(r, now, final, err)
		d = r.Download
		return true
	})
	if !ended {
		return
	}
	if err != nil {
		t.log.Warn("tabs: saving a download failed", "id", d.ID, "err", err)
		d = t.shownDownload(d)
		t.emit(Notice{Type: EventDownloadFailed, Tab: d.Tab, Text: textDownloadFailed(d.ID, d.Name, "failed: "+t.o.MaskTab(d.Tab, err.Error())),
			Data: downloadData(d), stamp: r.stamp})
		return
	}
	d = t.shownDownload(d)
	t.emit(Notice{Type: EventDownloadDone, Tab: d.Tab, Text: textDownloadDone(d.ID, d.Name, d.Bytes, d.Path), Data: downloadData(d), stamp: r.stamp})
}

// shownDownload returns d with what its tab chose (its name, address, path and error) as that
// tab's text may be shown (Options.MaskTab): notices and events carry these, and a notice can
// reach a call that is for another tab.
func (t *Tracker) shownDownload(d Download) Download {
	m := func(s string) string { return t.o.MaskTab(d.Tab, s) }
	d.Name, d.URL, d.Path, d.Error = m(d.Name), m(d.URL), m(d.Path), m(d.Error)
	return d
}

// endDownloadLocked records how a download ended.
func (t *Tracker) endDownloadLocked(r *dlRec, now time.Time, final string, err error) {
	r.finishing = false
	t.dl.release(r)
	r.DoneAt = &now
	if err != nil {
		r.State, r.Error = DownloadFailed, err.Error()
	} else {
		r.State, r.Path, r.Name = DownloadCompleted, final, filepath.Base(final)
		if fi, serr := os.Stat(final); serr == nil {
			r.Bytes = fi.Size()
		}
	}
	t.notifyLocked()
}

// cancelDownload removes what a canceled download left behind.
func (t *Tracker) cancelDownload(r *dlRec, dir string) {
	if src, ok := guidPath(dir, r.guid, ""); ok {
		for _, p := range []string{src, src + ".crdownload"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.log.Warn("tabs: removing a canceled download failed", "err", err)
			}
		}
	}
	now := time.Now()
	d := lockedGet(t, func() Download {
		r.finishing = false
		t.dl.release(r)
		r.State, r.DoneAt = DownloadCanceled, &now
		t.notifyLocked()
		return r.Download
	})
	d = t.shownDownload(d)
	t.emit(Notice{Type: EventDownloadFailed, Tab: d.Tab, Text: textDownloadFailed(d.ID, d.Name, "was canceled"), Data: downloadData(d), stamp: r.stamp})
}

func downloadData(d Download) map[string]any {
	m := map[string]any{"id": d.ID, "name": d.Name, "url": d.URL, "state": d.State, "bytes": d.Bytes}
	if d.Path != "" {
		m["path"] = d.Path
	}
	if d.Error != "" {
		m["error"] = d.Error
	}
	return m
}

// Downloads lists the session's downloads, oldest first.
func (t *Tracker) Downloads() []Download {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Download, 0, len(t.dl.recs))
	for _, r := range t.dl.recs {
		if !r.Private && t.o.Known.Fresh(r.stamp) {
			out = append(out, r.Download)
		}
	}
	return out
}

// GetDownload returns one download.
func (t *Tracker) GetDownload(id string) (Download, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r := t.dlLocked(id)
	if r == nil || r.Private || !t.o.Known.Fresh(r.stamp) {
		return Download{}, t.noDownload(id)
	}
	return r.Download, nil
}

func (t *Tracker) dlLocked(id string) *dlRec {
	for _, r := range t.dl.recs {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (t *Tracker) noDownload(id string) error {
	if t.dl.dir == "" {
		return action.New(CodeDownloadsOff, "this session does not handle downloads", "Downloads need a session download folder.")
	}
	return action.New(CodeDownloadNotFound, fmt.Sprintf("no download %s", id), "downloads(action=list) shows them.")
}

func (r *dlRec) done() bool { return r.State != DownloadInProgress && !r.finishing }

// WaitDownloads waits for downloads to finish. With an id it waits for that
// one. Without, it returns every finished download the agent has not been
// given by an earlier wait, at once if there are any (so a download that
// finished before the call is not missed), else the next one to finish.
func (t *Tracker) WaitDownloads(ctx context.Context, id string, timeout time.Duration) ([]Download, error) {
	if timeout <= 0 {
		timeout = DefaultDownloadWait
	}
	if err := lockedGet(t, func() error {
		if t.dl.dir == "" || (id != "" && t.dlLocked(id) == nil) {
			return t.noDownload(id)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var out []Download
	ok := t.waitUntil(ctx, time.Now().Add(timeout), func() bool {
		if t.closed {
			return false
		}
		out = out[:0]
		for _, r := range t.dl.recs {
			if (id == "" || r.ID == id) && r.done() && (id != "" || !r.claimed) && !r.Private && t.o.Known.Fresh(r.stamp) {
				out = append(out, r.Download)
			}
		}
		if len(out) == 0 {
			return false
		}
		for _, r := range t.dl.recs {
			if slices.ContainsFunc(out, func(d Download) bool { return d.ID == r.ID }) {
				r.claimed = true
			}
		}
		return true
	})
	if !ok {
		if ctx.Err() != nil {
			return nil, ctxErr(ctx, "waiting for downloads")
		}
		return nil, action.New(CodeDownloadTimeout, fmt.Sprintf("no download finished within %s", timeout),
			"downloads(action=list) shows the downloads still running; wait again with a longer timeout.")
	}
	return slices.Clone(out), nil
}

// CancelDownload stops a running download; its partial file is removed.
func (t *Tracker) CancelDownload(ctx context.Context, id string) error {
	var guid string
	var running bool
	if err := lockedGet(t, func() error {
		r := t.dlLocked(id)
		if r == nil {
			return t.noDownload(id)
		}
		guid, running = r.guid, r.State == DownloadInProgress && !r.finishing
		return nil
	}); err != nil {
		return err
	}
	if !running {
		return nil
	}
	_, err := cdproto.Call(ctx, t.conn.Browser(), browser.CancelDownload, browser.CancelDownloadParams{GUID: guid})
	return agentErr(err, CodeDownloadNotFound, "canceling "+id+" failed", "downloads(action=get) shows its state.")
}

// DownloadsRequest is a `downloads` tool call.
type DownloadsRequest struct {
	// Action is list (default), get, wait or cancel.
	Action    string `json:"action,omitempty"`
	ID        string `json:"id,omitempty"`
	TimeoutMS int    `json:"timeout_ms,omitempty"`
}

// DownloadsResult is the answer to a `downloads` call.
type DownloadsResult struct {
	Downloads []Download `json:"downloads"`
	Dir       string     `json:"dir,omitempty"`
}

// HandleDownloads runs a `downloads` tool call.
func (t *Tracker) HandleDownloads(ctx context.Context, req DownloadsRequest) (DownloadsResult, error) {
	dir := lockedGet(t, func() string { return t.dl.dir })
	switch req.Action {
	case "", "list":
		return DownloadsResult{Downloads: t.Downloads(), Dir: dir}, nil
	case "get":
		d, err := t.GetDownload(req.ID)
		if err != nil {
			return DownloadsResult{}, err
		}
		return DownloadsResult{Downloads: []Download{d}, Dir: dir}, nil
	case "wait":
		ds, err := t.WaitDownloads(ctx, req.ID, time.Duration(req.TimeoutMS)*time.Millisecond)
		return DownloadsResult{Downloads: ds, Dir: dir}, err
	case "cancel":
		if err := t.CancelDownload(ctx, req.ID); err != nil {
			return DownloadsResult{}, err
		}
		d, err := t.GetDownload(req.ID)
		return DownloadsResult{Downloads: []Download{d}, Dir: dir}, err
	}
	return DownloadsResult{}, action.New(CodeInvalidArgs, fmt.Sprintf("unknown downloads action %q", req.Action),
		"Use list, get, wait or cancel.")
}
