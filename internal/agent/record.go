package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/shot"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// The action log: every command an agent sends is logged once it has returned, in the session it
// ran on (see internal/record). What is logged is what the agent sent and what it was shown;
// the store masks every string again before it reaches the disk. Nothing of the page is captured
// while a person has the session under a private pause.

// recCall is the log's view of one command while it runs.
type recCall struct {
	tool  string
	start time.Time

	mu          sync.Mutex
	began       bool
	sessionID   string
	sessionName string
	profile     string
	tab         string
	urlBefore   string
	urlAfter    string
	private     bool
	pre         record.SessionRef // the call's session before it ran, if it named or held one
	targets     []record.Target
	before      []byte
	after       []byte
	notes       []string
	steps       []*recStep
	passwords   map[string]bool // texts the call sent to password fields
}

// recStep is one step of a batch.
type recStep struct {
	i         int
	tool      string
	args      map[string]any
	start     time.Time
	ms        int64
	tab       string
	urlBefore string
	urlAfter  string
	private   bool
	res       *tools.Result
	mu        sync.Mutex
	targets   []record.Target
}

type recKey struct{}

func recOf(ctx context.Context) *recCall {
	c, _ := ctx.Value(recKey{}).(*recCall)
	return c
}

// targetTools resolve elements the log keeps locators for; thumbTools change the page and get
// screenshots when record.thumbs asks for them.
var (
	targetTools = map[string]bool{"click": true, "fill": true, "act": true, "batch": true}
	thumbTools  = map[string]bool{"open": true, "click": true, "fill": true, "act": true, "batch": true, "dialog": true,
		"tabs": true, "eval": true}
)

// toTarget turns a resolved element into the log's target: its locator bundle is built from
// what the page gave after the agent channel's masker has seen each value whole.
func (a *Agent) toTarget(t page.ResolvedTarget) record.Target {
	return record.Target{Desc: t.Desc, Ref: t.Ref, Role: t.Role, Name: t.Name, Locators: t.Bundle(a.svc.MaskClipped)}
}

func (a *Agent) callSink(c *recCall) func(page.ResolvedTarget) {
	return func(t page.ResolvedTarget) {
		tg := a.toTarget(t)
		c.mu.Lock()
		if len(c.targets) < 50 {
			c.targets = append(c.targets, tg)
		}
		c.mu.Unlock()
	}
}

func (a *Agent) stepSink(s *recStep) func(page.ResolvedTarget) {
	return func(t page.ResolvedTarget) {
		tg := a.toTarget(t)
		s.mu.Lock()
		if len(s.targets) < 50 {
			s.targets = append(s.targets, tg)
		}
		s.mu.Unlock()
	}
}

// recordCalls wraps a handler so that each call is logged.
func (a *Agent) recordCalls(tool string, h tools.Handler) tools.Handler {
	return func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
		if !a.svc.Recording() {
			return h(ctx, c)
		}
		rc := &recCall{tool: tool, start: time.Now()}
		// The session the call is for, as it is before the call runs: a call that ends its
		// session (a close) cannot be traced to it afterwards, once the session is gone and its
		// recording closed.
		rc.pre = a.sessionOfCall(c, &tools.Result{}, CallerOf(ctx, c).Owner)
		res, err := h(context.WithValue(ctx, recKey{}, rc), c)
		r := res
		if err != nil && (r == nil || r.Error == nil) {
			r = tools.ErrorResult(err)
		}
		if notice := a.logCall(ctx, c, rc, r); notice != nil && res != nil {
			res.Notices = append(res.Notices, *notice)
		}
		return res, err
	}
}

// privateNow reports whether a person has the session under a private pause.
func (a *Agent) privateNow(id string) bool {
	ss := a.svc.Manager().Lookup(id)
	return ss != nil && ss.PrivatelyPaused()
}

// recBefore notes, on the first browser a call reaches, where it starts, and returns the
// context the call runs with: one that collects the elements it acts on, when the log keeps
// locators. Screenshots before the action are taken here when record.thumbs = both.
func (a *Agent) recBefore(ctx context.Context, c *tools.Call, rc *recCall, b *runtime.Browser) context.Context {
	rt := b.Session()
	rc.mu.Lock()
	first := !rc.began
	rc.began = true
	rc.sessionID, rc.sessionName, rc.profile = rt.ID(), rt.Name(), rt.Profile()
	rc.mu.Unlock()
	ctx = page.WithPasswordSink(ctx, func(text string) {
		rt.NotePassword(text)
		rc.mu.Lock()
		defer rc.mu.Unlock()
		if rc.passwords == nil {
			rc.passwords = map[string]bool{}
		}
		rc.passwords[text] = true
	})
	if !first {
		return ctx
	}
	if a.privateNow(rt.ID()) {
		rc.mu.Lock()
		rc.private = true
		rc.mu.Unlock()
		return ctx
	}
	tab := b.Tabs.ActiveTab()
	rc.mu.Lock()
	rc.tab, rc.urlBefore = tab, shownURL(b, tab)
	rc.mu.Unlock()
	cfg := a.svc.RecordConfig()
	if cfg.Locators && targetTools[rc.tool] {
		ctx = page.WithTargetSink(ctx, a.callSink(rc))
	}
	if cfg.ThumbsMode() == "both" && a.wantsThumb(c) {
		img, note := a.thumb(ctx, b, tab)
		rc.mu.Lock()
		rc.before = img
		if note != "" {
			rc.notes = append(rc.notes, "before screenshot skipped: "+note)
		}
		rc.mu.Unlock()
	}
	return ctx
}

// recAfter notes where the call ended and takes the screenshot after it (record.thumbs).
func (a *Agent) recAfter(ctx context.Context, c *tools.Call, rc *recCall, b *runtime.Browser) {
	id := b.Session().ID()
	if a.privateNow(id) {
		rc.mu.Lock()
		rc.private = true
		rc.mu.Unlock()
		return
	}
	tab := b.Tabs.ActiveTab()
	rc.mu.Lock()
	rc.tab, rc.urlAfter = tab, shownURL(b, tab)
	rc.mu.Unlock()
	if t := a.svc.RecordConfig().ThumbsMode(); (t == "after" || t == "both") && a.wantsThumb(c) && ctx.Err() == nil {
		img, note := a.thumb(ctx, b, tab)
		rc.mu.Lock()
		rc.after = img
		if note != "" {
			rc.notes = append(rc.notes, "after screenshot skipped: "+note)
		}
		rc.mu.Unlock()
	}
}

// wantsThumb reports whether a call changes the page (a page tool, not a read-only action).
func (a *Agent) wantsThumb(c *tools.Call) bool {
	if c == nil || !thumbTools[c.Tool] {
		return false
	}
	var p struct {
		Action string `json:"action"`
	}
	_ = json.Unmarshal(c.Args, &p)
	if s, ok := tools.Lookup(c.Tool); ok && s.ReadOnlyFor(p.Action) {
		return false
	}
	return true
}

// thumb takes a small screenshot of a tab through the masked-screenshot path: every field that
// may show a secret is painted over, and when that cannot be done the capture fails closed and
// nothing is kept. It returns the JPEG, or why there is none.
func (a *Agent) thumb(ctx context.Context, b *runtime.Browser, tab string) ([]byte, string) {
	if a.privateNow(b.Session().ID()) {
		return nil, "a person has the session under a private pause"
	}
	pg, tab, err := b.Page(tab)
	if err != nil {
		return nil, string(action.CodeOf(err))
	}
	if err := b.Tabs.Blocked(tab); err != nil {
		return nil, string(action.CodeOf(err))
	}
	o := page.ScreenshotOptions{Scope: shot.ScopeViewport, Format: shot.JPEG, Quality: 50, MaxDim: 640, MaxBytes: 200 << 10,
		Hidden: shot.HiddenRefuse, Timeout: 5 * time.Second}
	if b.Session().Headless() {
		o.Hidden = shot.HiddenTry
	}
	sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	img, ar := pg.Screenshot(sctx, o)
	if ar != nil && ar.Error != nil {
		return nil, string(ar.Error.Code)
	}
	if img == nil || len(img.Data) == 0 {
		return nil, "no image"
	}
	if img.Format != shot.JPEG {
		return nil, "the image was not a JPEG"
	}
	return img.Data, ""
}

// recStepBegin starts the log's view of one batch step.
func (a *Agent) recStepBegin(ctx context.Context, b *runtime.Browser, i int, st tools.BatchStep) (context.Context, *recStep) {
	rc := recOf(ctx)
	if rc == nil {
		return ctx, nil
	}
	// A step reports its own targets, or none: the batch's sink does not reach steps that read
	// (eval, read, snapshot …).
	ctx = page.WithTargetSink(ctx, nil)
	s := &recStep{i: i, tool: st.Tool, args: st.Args, start: time.Now()}
	rc.mu.Lock()
	private := rc.private
	rc.steps = append(rc.steps, s)
	rc.mu.Unlock()
	if private || a.privateNow(b.Session().ID()) {
		s.private = true
		return ctx, s
	}
	s.tab = b.Tabs.ActiveTab()
	s.urlBefore = shownURL(b, s.tab)
	if a.svc.RecordConfig().Locators && targetTools[st.Tool] {
		ctx = page.WithTargetSink(ctx, a.stepSink(s))
	}
	return ctx, s
}

// recStepEnd completes a batch step's view.
func (a *Agent) recStepEnd(s *recStep, b *runtime.Browser, r *tools.Result) {
	if s == nil {
		return
	}
	s.ms = time.Since(s.start).Milliseconds()
	s.res = r
	if s.private || a.privateNow(b.Session().ID()) {
		s.private = true
		return
	}
	s.tab = b.Tabs.ActiveTab()
	s.urlAfter = shownURL(b, s.tab)
}

// logCall writes the entries of a finished call. It returns a notice for the agent when the
// session's log just reached its size limit.
func (a *Agent) logCall(ctx context.Context, c *tools.Call, rc *recCall, r *tools.Result) *tools.Notice {
	st := a.svc.Recordings()
	if st == nil || r == nil {
		return nil
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	ref := record.SessionRef{ID: rc.sessionID, Name: rc.sessionName, Profile: rc.profile}
	if ref.ID == "" {
		owner := CallerOf(ctx, c).Owner
		ref = a.namedSessionOf(c, r)
		if ref.ID == "" {
			ref = rc.pre // the session the call ended, or another that is gone
		}
		if ref.ID == "" {
			ref = a.heldSessionOf(owner)
		}
		if ref.ID == "" {
			return nil // the call never named or reached a session
		}
		// A call refused before it reached the session (another agent holds it, it is paused for
		// someone else …) goes only into a log of a session the caller holds: naming a session
		// gives no right to write to its log.
		if r.IsError() && !a.holds(ref.ID, owner) {
			return nil
		}
	}
	private := rc.private || a.privateNow(ref.ID)
	owner := CallerOf(ctx, c).Owner
	e := &record.Entry{TS: rc.start, Source: record.SourceOf(owner), Caller: owner, Tool: rc.tool,
		Args: hidePasswords(argsJSON(c), rc.passwords), MS: time.Since(rc.start).Milliseconds(), OK: !r.IsError(), Notes: rc.notes}
	// The entry is stamped with the clock's count the call began at, before its arguments were
	// judged: a call a change overtook is logged as from before it.
	if cs, ok := ctx.Value(stampKey{}).(*callStamp); ok {
		e.Stamp = cs.began
	}
	if m := replayOf(ctx); m != nil {
		e.Source, e.Replay = record.SourceReplay, m.run+":"+m.step
	}
	e.Action = actionOf(c)
	e.Error = errorOf(r)
	if private {
		e.Private = true
		e.Result = privateResult(r)
		e.Notes = append(e.Notes, "a person had the session under a private pause: nothing of the page was recorded")
	} else {
		e.Tab, e.URLBefore = rc.tab, rc.urlBefore
		e.URLAfter = firstNonEmpty(r.URL, rc.urlAfter)
		e.TitleAfter = r.Title
		if r.Tab != "" {
			e.Tab = r.Tab
		}
		e.Result = a.resultOf(r)
		e.Targets = rc.targets
		e.SetThumbs(rc.before, rc.after)
	}
	id, first, err := st.Append(ref, e)
	if err != nil {
		if first {
			return &tools.Notice{Type: "recording_limit", Text: "this session's action log reached its size limit; later commands are not logged"}
		}
		return nil
	}
	for _, s := range rc.steps {
		a.logStep(st, ref, id, owner, s, rc.passwords, private, e.Stamp)
	}
	return nil
}

// logStep writes the entry of one batch step. stamp is the batch's own (Entry.Stamp): a step's
// arguments came in with the batch and were judged with it.
func (a *Agent) logStep(st *record.Store, ref record.SessionRef, parent, owner string, s *recStep, passwords map[string]bool, private bool, stamp uint64) {
	i := s.i + 1 // counted from 1, as batch reports its steps
	args, _ := json.Marshal(s.args)
	e := &record.Entry{TS: s.start, Source: record.SourceOf(owner), Caller: owner, Tool: s.tool, Parent: parent, Step: &i,
		Args: hidePasswords(args, passwords), MS: s.ms, OK: s.res != nil && !s.res.IsError(), Stamp: stamp}
	if v, ok := s.args["action"].(string); ok {
		e.Action = v
	}
	if s.res == nil {
		e.Notes = append(e.Notes, "the step did not run")
	} else {
		e.Error = errorOf(s.res)
	}
	if private || s.private {
		e.Private = true
		if s.res != nil {
			e.Result = privateResult(s.res)
		}
	} else {
		e.Tab, e.URLBefore, e.URLAfter = s.tab, s.urlBefore, s.urlAfter
		if s.res != nil {
			e.URLAfter = firstNonEmpty(s.res.URL, s.urlAfter)
			e.Result = a.resultOf(s.res)
		}
		s.mu.Lock()
		e.Targets = s.targets
		s.mu.Unlock()
	}
	_, _, _ = st.Append(ref, e)
}

// sessionOfCall finds the session of a call that did not reach a browser through run: the
// session its result names, its session argument, or the transport's; a session that just
// closed is found among the recordings while they are open; else the one session the caller
// holds.
func (a *Agent) sessionOfCall(c *tools.Call, r *tools.Result, owner string) record.SessionRef {
	if ref := a.namedSessionOf(c, r); ref.ID != "" {
		return ref
	}
	return a.heldSessionOf(owner)
}

// namedSessionOf is the session a call or its result names (or the transport's), if it is
// still there or its recording still open.
func (a *Agent) namedSessionOf(c *tools.Call, r *tools.Result) record.SessionRef {
	var p struct {
		Session string `json:"session"`
		Name    string `json:"name"`
		Action  string `json:"action"`
	}
	if c != nil {
		_ = json.Unmarshal(c.Args, &p)
	}
	cands := []string{r.Session, p.Session}
	if c != nil {
		if c.Tool == "session" {
			cands = append(cands, p.Name)
		}
		cands = append(cands, c.Session)
	}
	for _, ref := range cands {
		if ref == "" {
			continue
		}
		if ss := a.svc.Manager().Lookup(ref); ss != nil {
			return record.SessionRef{ID: ss.ID(), Name: ss.Name(), Profile: ss.Profile()}
		}
		if st := a.svc.Recordings(); st != nil {
			if m, ok := st.Find(ref); ok && m.Live {
				return record.SessionRef{ID: m.Session, Name: m.Name, Profile: m.Profile}
			}
		}
	}
	return record.SessionRef{}
}

// heldSessionOf is the session owner holds, when it holds exactly one: the session of a call that
// named none and was refused before reaching one (a pause, a lease).
func (a *Agent) heldSessionOf(owner string) record.SessionRef {
	var held *session.Session
	for _, ss := range a.svc.Manager().Sessions() {
		if owner != "" && a.holds(ss.ID(), owner) {
			if held != nil {
				return record.SessionRef{}
			}
			held = ss
		}
	}
	if held != nil {
		return record.SessionRef{ID: held.ID(), Name: held.Name(), Profile: held.Profile()}
	}
	return record.SessionRef{}
}

// holds reports whether owner holds the lease of session id.
func (a *Agent) holds(id, owner string) bool {
	if owner == "" {
		return false
	}
	ss := a.svc.Manager().Lookup(id)
	if ss == nil {
		return false
	}
	l := ss.Info().Lease
	return l != nil && l.Owner == owner
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func argsJSON(c *tools.Call) json.RawMessage {
	if c == nil || len(c.Args) == 0 {
		return nil
	}
	return c.Args
}

// hidePasswords replaces the texts a call sent to password fields where its arguments carry
// typed text (value, text, and the values of fields; in the steps of a batch too). The store
// hides them wherever else they show, but only as far as a value can be told from other text
// (not "abc" or "password"); here it is known what they are. A text with a placeholder names its
// secret and is left to the store.
func hidePasswords(args json.RawMessage, passwords map[string]bool) json.RawMessage {
	if len(passwords) == 0 || len(args) == 0 {
		return args
	}
	d := json.NewDecoder(bytes.NewReader(args))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return args // the store drops what it cannot read
	}
	hide := func(v any, s string) any {
		if passwords[s] && !vault.HasPlaceholder(s) {
			return vault.Marker(runtime.PlainPasswordName)
		}
		return v
	}
	var walk func(v any, typed bool) any
	walk = func(v any, typed bool) any {
		switch t := v.(type) {
		case string:
			if typed {
				return hide(v, t)
			}
		case json.Number:
			if typed {
				return hide(v, t.String())
			}
		case []any:
			for i := range t {
				t[i] = walk(t[i], typed)
			}
		case map[string]any:
			for k := range t {
				t[k] = walk(t[k], k == "value" || k == "text" || k == "fields" || typed && k != "target")
			}
		}
		return v
	}
	out, err := json.Marshal(walk(v, false))
	if err != nil {
		return nil
	}
	return out
}

func actionOf(c *tools.Call) string {
	if c == nil {
		return ""
	}
	var p struct {
		Action any `json:"action"`
	}
	_ = json.Unmarshal(c.Args, &p)
	s, _ := p.Action.(string)
	return s
}

func errorOf(r *tools.Result) *record.Error {
	if r == nil || !r.IsError() {
		return nil
	}
	e := r.Error
	if e == nil {
		return &record.Error{Code: string(tools.CodeInternal), Message: "the call failed"}
	}
	return &record.Error{Code: string(e.Code), Message: e.Message, Hint: e.Hint}
}

// textCut bounds the text handed to the store, which masks it again and cuts it shorter.
const textCut = 4000

// logText masks s whole with the agent channel's masker, and only then cuts it.
func (a *Agent) logText(s string) string {
	s = a.svc.MaskClipped(s)
	if utf8.RuneCountInString(s) <= textCut {
		return s
	}
	return string([]rune(s)[:textCut]) + "…"
}

// resultOf summarises what the agent was shown.
func (a *Agent) resultOf(r *tools.Result) *record.Result {
	out := &record.Result{Changed: r.Changed}
	for _, n := range r.Notices {
		out.Notices = append(out.Notices, record.Notice{Type: n.Type, Text: a.logText(n.Text)})
	}
	if s := r.Snapshot; s != nil {
		out.Snapshot = &record.Snapshot{Kind: s.Kind, Refs: s.Refs, Truncated: s.Truncated, Bytes: len(s.Text)}
	}
	if r.Text != "" {
		out.Text, out.TextBytes = a.logText(r.Text), len(r.Text)
	}
	if r.Data != nil {
		if b, err := json.Marshal(r.Data); err == nil {
			out.DataBytes = len(b)
			if len(b) <= 2048 {
				out.Data = b
			}
		}
	}
	for _, ar := range r.Artifacts {
		out.Artifacts = append(out.Artifacts, record.Artifact{Kind: ar.Kind, Path: ar.Path, Bytes: ar.Bytes})
	}
	return out
}

// privateResult keeps only the notice types of a result taken under a private pause.
func privateResult(r *tools.Result) *record.Result {
	out := &record.Result{}
	for _, n := range r.Notices {
		out.Notices = append(out.Notices, record.Notice{Type: n.Type})
	}
	return out
}

// ---- the record tool ----

// maxLogEntries bounds record(action=log).
const maxLogEntries = 100

func (a *Agent) record(ctx context.Context, c *tools.Call) (*tools.Result, error) {
	p, bad := decode[tools.RecordServedParams](a, ctx, c)
	if bad != nil {
		return bad, nil
	}
	if p.Action == "run" {
		// Running a script does not need the action log (its steps are logged when it is on).
		return a.replayRun(ctx, c, p)
	}
	st := a.svc.Recordings()
	if st == nil || !a.svc.Recording() {
		return a.fail(ctx, c, action.New(record.CodeUnavailable, "the action log is turned off in this server",
			"Use events for what happened in the session; ask the user to set record.enabled = true."))
	}
	switch p.Action {
	case "", "log", "export":
	case "save":
		return a.replaySave(ctx, c, p)
	default:
		return a.fail(ctx, c, invalid(fmt.Sprintf("record %s is not available in this build", p.Action), "use log, export, save or run"))
	}
	if p.Name != "" || len(p.Params) > 0 {
		return a.fail(ctx, c, invalid("name and params are for save and run", "remove them, or set action"))
	}
	return a.run(ctx, c, p.Session, session.Read, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		id := b.Session().ID()
		if p.Action == "export" {
			return a.exportTrace(ctx, b, st, id)
		}
		last := p.Last
		if last <= 0 {
			last = 10
		}
		last = min(last, maxLogEntries)
		// Only what was logged since the service last learned a value it hides is shown.
		pg, err := st.Read(id, record.Query{Last: last, Fresh: a.svc.Known().Fresh})
		if err != nil {
			if action.CodeOf(err) == record.CodeUnavailable {
				return &tools.Result{OK: true, Text: "no actions logged yet in this session"}, nil
			}
			return nil, err
		}
		text := renderLog(pg.Entries, a.maxTokens)
		if pg.Hidden > 0 {
			note := epoch.Note(pg.Hidden, "action")
			if len(pg.Entries) == 0 {
				text = note
			} else {
				text += "\n" + note
			}
		}
		return &tools.Result{OK: true, Text: text}, nil
	})
}

// exportTrace writes the session's trace archive into its export folder.
func (a *Agent) exportTrace(ctx context.Context, b *runtime.Browser, st *record.Store, id string) (*tools.Result, error) {
	dir := b.Session().ExportDir()
	if dir == "" {
		return nil, action.New(record.CodeExportPathDenied, "this session has no export folder", "Ask the user to export the trace with `reya-browser trace export`.")
	}
	if _, ok := st.Find(id); !ok {
		return nil, action.New(record.CodeUnavailable, "nothing has been logged in this session yet", "Act on the page first.")
	}
	name := fmt.Sprintf("%s-%s%s", record.SafeName(a.svc.Mask(b.Session().Name())), time.Now().UTC().Format("20060102T150405Z"), record.TraceExt)
	path := filepath.Join(dir, name)
	o := a.svc.TraceOptions(id, true)
	// The DOM recording is the operator's: an agent's trace leaves it out.
	o.NoDOM = true
	// So is what was logged before the service last learned a value it hides.
	o.Fresh = a.svc.Known().Fresh
	man, n, err := st.ExportFile(ctx, id, path, o)
	if err != nil {
		return nil, err
	}
	data := map[string]any{"path": path, "bytes": n, "contents": man.Contents}
	if len(man.Notes) > 0 {
		data["notes"] = man.Notes
	}
	return &tools.Result{OK: true, Data: data,
		Artifacts: []tools.Artifact{{Kind: "trace", Path: path, Bytes: n, MIME: "application/zip"}}}, nil
}

// renderLog renders entries one per line, oldest first, within a token budget.
func renderLog(entries []record.Entry, maxTokens int) string {
	if len(entries) == 0 {
		return "no actions logged yet in this session"
	}
	var b strings.Builder
	budget := maxTokens * 4
	// Built newest first so the budget keeps the latest; written oldest first.
	lines := make([]string, 0, len(entries))
	used := 0
	for i := len(entries) - 1; i >= 0; i-- {
		l := entries[i].Line()
		if used+len(l) > budget && len(lines) > 0 {
			break
		}
		used += len(l) + 1
		lines = append(lines, l)
	}
	if n := len(entries) - len(lines); n > 0 {
		fmt.Fprintf(&b, "(%d older entries left out to fit the budget)\n", n)
	}
	for i := len(lines) - 1; i >= 0; i-- {
		b.WriteString(lines[i])
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}
