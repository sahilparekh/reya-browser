package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/events"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/record"
	"github.com/sahilparekh/reya-browser/internal/record/replay"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Replay scripts (see internal/record/replay): record(action=save) turns the caller's session's
// action log into a script in the session's export folder; record(action=run) runs a script from
// there or from the operator's library.
//
// A run sends every step through the same dispatch the caller's own calls go through (the
// transport's, when it gave one), as the same caller: the lease, the pause rules, pacing, the
// secret rules, wall detection, tool filters and the action log all apply exactly as if the
// caller had sent the steps one at a time. Finding a step's element again is a read of the page
// (isolated world, bounded) under the same lease rules as a snapshot. No step is ever sent twice:
// a step that fails stops the run with the step and the reason, so the agent can take over.

// replayKey marks the calls a replay run sends, so the action log says which run and step sent
// them.
type replayKey struct{}

type replayMark struct{ run, step string }

func replayOf(ctx context.Context) *replayMark {
	m, _ := ctx.Value(replayKey{}).(*replayMark)
	return m
}

// served is the agent's own bound registry, for runs whose transport gave no dispatch.
func (a *Agent) servedRegistry() (*tools.Registry, error) {
	a.servedOnce.Do(func() { a.served, a.servedErr = a.Registry() })
	return a.served, a.servedErr
}

func (a *Agent) replaySave(ctx context.Context, c *tools.Call, p tools.RecordServedParams) (*tools.Result, error) {
	if p.Name == "" {
		return a.fail(ctx, c, tools.MissingParam("name", "a script name such as app.test/login"))
	}
	if err := replay.CheckName(p.Name); err != nil {
		return a.fail(ctx, c, err)
	}
	// Saving writes into the session's export folder, which its runs read: only the agent that
	// drives the session may do it.
	return a.run(ctx, c, p.Session, session.Drive, func(ctx context.Context, b *runtime.Browser) (*tools.Result, error) {
		rt := b.Session()
		dir := rt.ExportDir()
		if dir == "" {
			return nil, action.New(record.CodeExportPathDenied, "this session has no export folder",
				"Ask the user to save the script with `reya-browser replay save`.")
		}
		lib := replay.Library{Root: filepath.Join(dir, "replays")}
		saved, path, body, hidden, err := a.svc.SaveAgentReplay(ctx, rt.ID(), replay.SaveOptions{Name: p.Name, Last: p.Last, Params: p.Params}, lib)
		if err != nil {
			if hidden > 0 && action.CodeOf(err) == replay.CodeInvalid {
				// Said whatever the older commands held: they are never looked at.
				ae := *action.AsError(err)
				ae.Hint = strings.TrimSpace(ae.Hint + " " + epoch.Note(hidden, "action") + ".")
				return nil, &ae
			}
			return nil, err
		}
		res := SaveResult(saved, path, int64(len(body)))
		if hidden > 0 {
			res.Text += "\nnote: " + epoch.Note(hidden, "action")
		}
		return res, nil
	})
}

// SaveResult reports a saved script.
func SaveResult(saved *replay.Saved, path string, n int64) *tools.Result {
	s := saved.Script
	params := make([]string, 0, len(s.Params))
	for _, p := range s.Params {
		params = append(params, p.Name)
	}
	data := map[string]any{"name": s.Name, "path": path, "steps": len(s.Steps), "params": params,
		"secrets": s.SecretNames(), "kept": saved.Kept, "dropped": saved.Dropped}
	if len(saved.Warnings) > 0 {
		data["warnings"] = saved.Warnings
	}
	var b strings.Builder
	fmt.Fprintf(&b, "saved replay script %s: %d steps from %d commands (%d left out)", s.Name, len(s.Steps), saved.Kept, saved.Dropped)
	if len(params) > 0 {
		fmt.Fprintf(&b, "; params %s", strings.Join(params, ", "))
	}
	if sn := s.SecretNames(); len(sn) > 0 {
		fmt.Fprintf(&b, "; secrets %s", strings.Join(sn, ", "))
	}
	for _, w := range saved.Warnings {
		b.WriteString("\nnote: " + w)
	}
	b.WriteString("\nfile: " + path)
	return &tools.Result{OK: true, Data: data, Text: b.String(),
		Artifacts: []tools.Artifact{{Kind: "replay", Path: path, Bytes: n, MIME: "application/json"}}}
}

// sessionPrefix asks a run for the copy of a script in the session's own export folder (one the
// agent saved there) rather than the operator's library.
const sessionPrefix = "./"

// loadScript finds a script. The operator's library comes first; a script of that name in the
// export folder of the session the run goes to is used when the library has none, or when the
// name asks for it ("./name"), and only when the caller holds that session. No session is
// started to look. The script is parsed strictly and checked by the masker.
func (a *Agent) loadScript(ctx context.Context, c *tools.Call, ref, name string) (*replay.Script, string, []tools.Notice, error) {
	sessionOnly := strings.HasPrefix(name, sessionPrefix)
	name = strings.TrimPrefix(name, sessionPrefix)
	caller := CallerOf(ctx, c)
	if ref == "" && c != nil {
		ref = c.Session
	}
	if ref == "" {
		ref = a.heldSession(caller.Owner)
	}
	var dir string
	var notices []tools.Notice
	if ss := a.svc.Manager().Lookup(ref); ref != "" && ss != nil && a.holds(ss.ID(), caller.Owner) {
		sn, err := a.svc.Use(ctx, caller, ss.ID(), session.Read, func(_ context.Context, b *runtime.Browser) error {
			dir = b.Session().ExportDir()
			return nil
		})
		notices = sessionNotices(sn)
		if err != nil && action.CodeOf(err) == session.CodePaused {
			return nil, "", notices, pausedErr("", action.AsError(err))
		}
	}
	readSession := func() ([]byte, error) {
		if dir == "" {
			return nil, action.New(replay.CodeNotFound, fmt.Sprintf("there is no replay script %q in this session", name),
				"A session's own scripts are read only by the agent that holds the session.")
		}
		b, path, err := (replay.Library{Root: filepath.Join(dir, "replays")}).Read(name)
		// A script an agent saved before the service learned a value it hides is not used any
		// more, whatever it holds: it is made of commands that were judged without the value,
		// and checking it now (below, and step by step in a run) would answer a guess.
		if err == nil && !a.svc.AgentReplayFresh(path) {
			return nil, action.New(replay.CodeInvalid,
				fmt.Sprintf("the script %q of this session was saved before a secret was added, changed or provided, and is no longer used", name),
				"Do the task again and save it again, or ask the user to save it with `reya-browser replay save`.")
		}
		return b, err
	}
	var body []byte
	var where string
	var err error
	if sessionOnly {
		body, err = readSession()
		where = "session"
	} else {
		body, _, err = a.svc.Replays().Read(name)
		where = "library"
		if action.CodeOf(err) == replay.CodeNotFound && dir != "" {
			if b, serr := readSession(); serr == nil {
				body, where, err = b, "session", nil
			}
		}
	}
	if err != nil {
		return nil, "", notices, err
	}
	s, err := replay.Parse(body, a.svc.RecordConfig().ReplayMaxSteps)
	if err != nil {
		return nil, "", notices, err
	}
	if s.Name != name {
		return nil, "", notices, action.New(replay.CodeInvalid, fmt.Sprintf("the file of %q names the script %q", name, s.Name),
			"The name inside the script must match its file name.")
	}
	if err := a.svc.CheckReplayText(body); err != nil {
		return nil, "", notices, err
	}
	return s, where, notices, nil
}

// heldSession is the one session owner holds the lease of, or "".
func (a *Agent) heldSession(owner string) string {
	held := ""
	for _, ss := range a.svc.Manager().Sessions() {
		if a.holds(ss.ID(), owner) {
			if held != "" {
				return ""
			}
			held = ss.Name()
		}
	}
	return held
}

// bindParams checks the values given for a run against the script's parameters.
func (a *Agent) bindParams(s *replay.Script, given map[string]string) (map[string]string, error) {
	declared := map[string]replay.Param{}
	var missing []string
	for _, p := range s.Params {
		declared[p.Name] = p
		if _, ok := given[p.Name]; !ok {
			missing = append(missing, p.Name)
		}
	}
	var unknown []string
	for k := range given {
		if _, ok := declared[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		return nil, action.New(replay.CodeParamInvalid, fmt.Sprintf("the script has no parameter %s", strings.Join(quoteAll(unknown), ", ")),
			"Its parameters: "+strings.Join(paramNames(s), ", ")+".")
	}
	if len(missing) > 0 {
		return nil, action.New(replay.CodeParamMissing, fmt.Sprintf("give params %s", strings.Join(missing, ", ")),
			paramHint(s))
	}
	out := map[string]string{}
	for name, v := range given {
		p := declared[name]
		switch {
		case len(v) > 2000:
			return nil, action.New(replay.CodeParamInvalid, fmt.Sprintf("params.%s is longer than 2000 characters", name), "")
		case p.Secret && !replay.IsPlaceholder(v):
			return nil, action.New(replay.CodeParamInvalid, fmt.Sprintf("params.%s is a secret parameter: give a secret reference", name),
				"Pass <secret>NAME</secret>; the value comes from the vault, under its site rules.")
		case !p.Secret && a.svc.MaskClipped(v) != v:
			return nil, action.New(replay.CodeParamInvalid, fmt.Sprintf("params.%s is a secret value", name),
				"Pass secrets as <secret>NAME</secret>, never as their value.")
		case vault.HasPlaceholder(v):
			if _, err := vault.ParsePlaceholders(v); err != nil {
				return nil, action.New(replay.CodeParamInvalid, fmt.Sprintf("params.%s has a malformed secret placeholder", name), "")
			}
		}
		out[name] = v
	}
	return out, nil
}

func paramNames(s *replay.Script) []string {
	out := make([]string, 0, len(s.Params))
	for _, p := range s.Params {
		out = append(out, p.Name)
	}
	if len(out) == 0 {
		out = append(out, "none")
	}
	return out
}

func paramHint(s *replay.Script) string {
	parts := make([]string, 0, len(s.Params))
	for _, p := range s.Params {
		switch {
		case p.Secret:
			parts = append(parts, fmt.Sprintf("%s (a secret: <secret>NAME</secret>)", p.Name))
		case p.Example != "":
			parts = append(parts, fmt.Sprintf("%s (recorded as %q)", p.Name, clip(p.Example, 60)))
		default:
			parts = append(parts, p.Name)
		}
	}
	return "The script takes " + strings.Join(parts, ", ") + "."
}

func quoteAll(v []string) []string {
	out := make([]string, len(v))
	for i, s := range v {
		out[i] = fmt.Sprintf("%q", clip(s, 40))
	}
	return out
}

// pausedErr is REPLAY_PAUSED for a step a pause stopped (step "" before the run started).
func pausedErr(step string, cause *action.Error) error {
	msg := "the session is paused for a person"
	if step != "" {
		msg = fmt.Sprintf("step %s: %s", step, msg)
	}
	hint := "Wait for session.resumed (events), then run the script again, or continue by hand."
	if cause != nil && cause.Hint != "" {
		hint = cause.Hint
	}
	return action.New(replay.CodePaused, msg, hint)
}

// ---- running ----

// replayRun runs a script on the caller's session.
func (a *Agent) replayRun(ctx context.Context, c *tools.Call, p tools.RecordServedParams) (*tools.Result, error) {
	if p.Name == "" {
		return a.fail(ctx, c, tools.MissingParam("name", "the script to run"))
	}
	if err := replay.CheckName(strings.TrimPrefix(p.Name, sessionPrefix)); err != nil {
		return a.fail(ctx, c, err)
	}
	if p.Last != 0 {
		return a.fail(ctx, c, invalid("last is for log and save", "remove last"))
	}
	s, where, notices, err := a.loadScript(ctx, c, p.Session, p.Name)
	if err != nil {
		r, _ := a.finish(ctx, c, &tools.Result{Notices: notices}, nil, err)
		return r, nil
	}
	values, err := a.bindParams(s, p.Params)
	if err != nil {
		r, _ := a.finish(ctx, c, &tools.Result{Notices: notices}, nil, err)
		return r, nil
	}
	r := &replayRunner{a: a, c: c, s: s, values: values, ref: p.Session, where: where, notices: notices, owner: CallerOf(ctx, c).Owner,
		timeout: time.Duration(a.svc.RecordConfig().ReplayTimeoutMS) * time.Millisecond, run: newRunID(), start: time.Now()}
	return r.exec(ctx)
}

func newRunID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "r_" + hex.EncodeToString(b)
}

// replayRunner is one run of a script.
type replayRunner struct {
	a       *Agent
	c       *tools.Call
	s       *replay.Script
	values  map[string]string
	ref     string // the session the steps go to: the one named, then the one the first step used
	where   string // session or library
	timeout time.Duration
	run     string
	start   time.Time

	last    *tools.Result
	notices []tools.Notice
	ok      int
	steps   []map[string]any
	healed  []map[string]any
	owner   string
	// pending are events published before the run had a session its caller holds (a run whose
	// first step opens one). At most a few are kept; a run that never gets such a session drops
	// them with the runner, so nothing is filed under a session the caller does not drive, and
	// nothing waits on them.
	pending []events.Event
}

// secretLiteral returns the path of a string in args that the masker would hide, or "".
func (r *replayRunner) secretLiteral(args map[string]any) string {
	where := ""
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if where != "" {
			return
		}
		switch t := v.(type) {
		case string:
			if r.a.svc.MaskClipped(t) != t {
				where = path
			}
		case map[string]any:
			for k, x := range t {
				if r.a.svc.MaskClipped(k) != k {
					where = path + "." + k
					return
				}
				walk(path+"."+k, x)
			}
		case []any:
			for i, x := range t {
				walk(fmt.Sprintf("%s[%d]", path, i), x)
			}
		}
	}
	walk("args", args)
	return where
}

// observed are the step tools that take an observe parameter: the run asks for none (nobody
// reads it).
var observed = map[string]bool{"open": true, "click": true, "fill": true, "act": true}

func (r *replayRunner) exec(ctx context.Context) (*tools.Result, error) {
	r.publish(replay.EventStarted, map[string]any{"run": r.run, "name": r.s.Name, "steps": len(r.s.Steps),
		"params": paramNames(r.s), "source": r.where})
	for i := range r.s.Steps {
		st := &r.s.Steps[i]
		if ctx.Err() != nil {
			return r.fail(ctx, st, i, action.Cancelled(), nil, notActed)
		}
		r.c.Report(float64(i), float64(len(r.s.Steps)), fmt.Sprintf("replay step %s (%d/%d): %s", st.ID, i+1, len(r.s.Steps), st.Describe()))
		if i == 0 && r.s.Start != "" {
			want := replay.BindString(r.s.Start, r.values)
			got, err := r.waitURL(ctx, want)
			if err != nil {
				return r.fail(ctx, st, i, err, nil, notActed)
			}
			if !sameURL(got, want) {
				return r.fail(ctx, st, i, action.New(replay.CodeUnexpectedPage,
					fmt.Sprintf("the run starts on %s, but the page is on %s", want, displayURL(got)),
					"Open the start page first (or log in), then run the script again."), map[string]any{"expected": want, "actual": displayURL(got)}, notActed)
			}
		}
		args, err := st.DecodeArgs()
		if err != nil {
			return r.fail(ctx, st, i, action.New(replay.CodeInvalid, "the step's arguments cannot be read", ""), nil, notActed)
		}
		args = replay.Bind(args, r.values)
		// A secret reaches a page only through a placeholder, under its site rules: a literal
		// the masker knows (however the script or a parameter spelled it) stops the run.
		if where := r.secretLiteral(args); where != "" {
			return r.fail(ctx, st, i, action.New(replay.CodeSecretDenied,
				fmt.Sprintf("step %s: the value at %s is a secret's value, not a reference", st.ID, where),
				"Give secrets as <secret>NAME</secret>."), nil, notActed)
		}
		tab, _ := args["tab"].(string)
		var verdicts []map[string]any
		for _, slot := range []struct {
			key string
			t   *replay.Target
		}{{"target", st.Target}, {"to", st.To}} {
			if slot.t == nil {
				continue
			}
			fr, err := r.find(ctx, slot.t, tab)
			if err != nil {
				extra := map[string]any{}
				if fr != nil {
					extra["find"] = findData(fr)
				}
				return r.fail(ctx, st, i, err, extra, notActed)
			}
			args[slot.key] = fr.Ref
			v := map[string]any{"slot": slot.key, "verdict": fr.Verdict, "by": fr.By}
			if fr.Verdict == page.VerdictFallback {
				v["primary"] = fr.Primary
			}
			verdicts = append(verdicts, v)
		}
		if r.ref != "" {
			args["session"] = r.ref
		}
		if observed[st.Tool] {
			args["observe"] = "none"
		}
		raw, err := json.Marshal(args)
		if err != nil {
			return r.fail(ctx, st, i, action.New(replay.CodeInvalid, "the step's arguments cannot be encoded", ""), nil, notActed)
		}
		stepStart := time.Now()
		res := r.dispatch(ctx, st, raw)
		r.notices = append(r.notices, res.Notices...)
		if res.Session != "" && r.ref == "" {
			r.ref = res.Session
		}
		if res.IsError() {
			return r.fail(ctx, st, i, stepErr(st, res), map[string]any{"cause": causeOf(res)}, stateOf(st, res))
		}
		r.last = res
		if w := wallOf(res); w != "" {
			return r.fail(ctx, st, i, action.New(replay.CodeWall, fmt.Sprintf("step %s landed on a wall: %s", st.ID, w),
				"A person may need to solve it (see the notices and the session's stealth.wall event); continue by hand after it."), nil, acted)
		}
		if e := st.Expect; e != nil && e.URL != "" {
			want := replay.BindString(e.URL, r.values)
			got := res.URL
			if !sameURL(got, want) {
				got, err = r.waitURL(ctx, want)
				if err != nil {
					return r.fail(ctx, st, i, err, nil, acted)
				}
			}
			if !sameURL(got, want) {
				return r.fail(ctx, st, i, action.New(replay.CodeUnexpectedPage,
					fmt.Sprintf("after step %s the page is on %s, not %s", st.ID, displayURL(got), want),
					"The step ran; look at the page (snapshot) and continue by hand, or fix the script."),
					map[string]any{"expected": want, "actual": displayURL(got)}, acted)
			}
		}
		r.ok++
		rec := map[string]any{"step": st.ID, "tool": st.Tool, "ok": true, "ms": time.Since(stepStart).Milliseconds()}
		if len(verdicts) > 0 {
			rec["found"] = verdicts
			for _, v := range verdicts {
				if v["verdict"] == page.VerdictFallback {
					h := map[string]any{"step": st.ID, "by": v["by"], "primary": v["primary"]}
					r.healed = append(r.healed, h)
					r.publish(replay.EventHealed, map[string]any{"run": r.run, "name": r.s.Name, "step": st.ID, "by": v["by"], "primary": v["primary"]})
				}
			}
		}
		r.steps = append(r.steps, rec)
		r.publish(replay.EventStep, map[string]any{"run": r.run, "name": r.s.Name, "step": st.ID, "tool": st.Tool, "ok": true})
	}
	ms := time.Since(r.start).Milliseconds()
	r.publish(replay.EventDone, map[string]any{"run": r.run, "name": r.s.Name, "steps": len(r.s.Steps), "ms": ms, "healed": len(r.healed)})
	data := map[string]any{"replay": map[string]any{"run": r.run, "name": r.s.Name, "steps": len(r.s.Steps), "steps_ok": r.ok,
		"healed": r.healed, "ms": ms, "source": r.where}}
	var b strings.Builder
	fmt.Fprintf(&b, "replay %s: %d/%d steps ok in %.1fs", r.s.Name, r.ok, len(r.s.Steps), float64(ms)/1000)
	for _, h := range r.healed {
		fmt.Fprintf(&b, "\n%s: element found by %v (the recorded %v did not find it)", h["step"], h["by"], h["primary"])
	}
	out := &tools.Result{OK: true, Data: data, Text: b.String(), Notices: dedupeNotices(r.notices), Changed: true}
	if r.last != nil {
		out.Session, out.Tab, out.URL, out.Title = r.last.Session, r.last.Tab, r.last.URL, r.last.Title
	}
	return r.a.finish(ctx, r.c, out, nil, nil)
}

// dispatch sends one step as the caller, through the transport's dispatch when there is one.
func (r *replayRunner) dispatch(ctx context.Context, st *replay.Step, args json.RawMessage) *tools.Result {
	ctx = context.WithValue(ctx, replayKey{}, &replayMark{run: r.run, step: st.ID})
	if d := tools.DispatchOf(ctx); d != nil {
		return d(ctx, st.Tool, args)
	}
	reg, err := r.a.servedRegistry()
	if err != nil {
		return tools.ErrorResult(err)
	}
	return reg.Invoke(ctx, &tools.Call{Tool: st.Tool, Args: args, Owner: r.c.Owner, Session: r.c.Session})
}

// find looks for a step's element until it is found or the step's time is up. Only reads are
// repeated; nothing is acted on until the element is found.
func (r *replayRunner) find(ctx context.Context, t *replay.Target, tab string) (*page.FindResult, error) {
	q := findQuery(t)
	deadline := time.Now().Add(r.timeout)
	wait := 100 * time.Millisecond
	var last *page.FindResult
	var lastErr error
	for {
		var fr *page.FindResult
		sn, err := r.a.svc.Use(ctx, CallerOf(ctx, r.c), r.ref, session.Read, func(ctx context.Context, b *runtime.Browser) error {
			pg, tb, err := b.Page(tab)
			if err != nil {
				return err
			}
			if err := b.Tabs.Blocked(tb); err != nil {
				return err
			}
			fctx, cancel := context.WithTimeout(ctx, min(5*time.Second, max(time.Until(deadline), time.Second)))
			defer cancel()
			fr, err = pg.Find(fctx, q)
			return err
		})
		r.notices = append(r.notices, sessionNotices(sn)...)
		switch {
		case err == nil && fr.Found():
			return fr, nil
		case err == nil:
			last = fr
		case action.CodeOf(err) == session.CodePaused:
			return nil, pausedErr("", action.AsError(err))
		case ctx.Err() != nil:
			return nil, action.Cancelled()
		case action.CodeOf(err) == action.CodeDialogOpen:
			return nil, action.New(replay.CodeStepFailed, "a JavaScript dialog is open",
				"Answer it with the dialog tool, then continue by hand.")
		case isSessionErr(err):
			return nil, action.Wrap(err, replay.CodeStepFailed, action.AsError(err).Message, action.AsError(err).Hint)
		default:
			lastErr = err // the page was between documents; look again
		}
		if !time.Now().Add(wait).Before(deadline) {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, action.Cancelled()
		case <-t.C:
		}
		wait = min(wait*2, 800*time.Millisecond)
	}
	desc := t.Desc
	if desc == "" {
		desc = strings.TrimSpace(t.Role + " " + t.Name)
	}
	if desc == "" {
		desc = t.Selector
	}
	if last == nil {
		msg := fmt.Sprintf("the element (%s) could not be looked for", clip(desc, 120))
		if lastErr != nil {
			msg += ": " + clip(action.AsError(lastErr).Message, 200)
		}
		return nil, action.New(replay.CodeLocatorNotFound, msg, "Take a snapshot, act on the element by hand, and continue with the remaining steps.")
	}
	if last.Verdict == page.VerdictAmbiguous {
		return last, action.New(replay.CodeLocatorAmbiguous,
			fmt.Sprintf("the element (%s) matches more than one element after %s", clip(desc, 120), r.timeout),
			"Pick the right one (candidates have refs), act on it, then continue with the remaining steps by hand.")
	}
	if last.Mismatch != "" {
		return last, action.New(replay.CodeLocatorNotFound,
			fmt.Sprintf("the element (%s) was not found: %s", clip(desc, 120), clip(last.Mismatch, 200)),
			"Nothing was done to it. Look at the page (snapshot); if the candidate is the right element, act on it by hand, then continue with the remaining steps.")
	}
	return last, action.New(replay.CodeLocatorNotFound,
		fmt.Sprintf("the element (%s) was not found after %s", clip(desc, 120), r.timeout),
		"Act on one of the candidates (or take a snapshot), then continue with the remaining steps by hand.")
}

// isSessionErr reports errors that looking again will not fix.
func isSessionErr(err error) bool {
	switch action.CodeOf(err) {
	case session.CodeNotFound, session.CodeLeased, session.CodeCrashed, session.CodeShuttingDown, tools.CodeNotImplemented:
		return true
	}
	return false
}

// findQuery maps a script target onto the page engine's query.
func findQuery(t *replay.Target) page.FindQuery {
	q := page.FindQuery{Role: t.Role, Name: t.Name, Selector: t.Selector}
	l := t.Locators
	if l == nil {
		return q
	}
	q.Tag = l.Tag
	if l.TestID != nil {
		q.TestAttr, q.TestValue = l.TestID.Attr, l.TestID.Value
	}
	q.Label, q.AriaLabel, q.Placeholder, q.NameAttr, q.Text = l.Label, l.AriaLabel, l.Placeholder, l.NameAttr, l.Text
	q.CSS, q.XPath = l.CSS, l.XPath
	q.CSSUnique, q.TextUnique = l.Unique["css"], l.Unique["text"]
	for _, h := range l.Shadow {
		if tag, id, err := replay.ParseHost(h); err == nil {
			q.Shadow = append(q.Shadow, page.ShadowHost{Tag: tag, ID: id})
		}
	}
	if n := len(l.Frame); n > 0 {
		q.InFrame = true
		if u, err := url.Parse(l.Frame[n-1].URL); err == nil && u.Scheme != "" && u.Host != "" {
			q.FrameOrigin = strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
		}
	}
	return q
}

func findData(fr *page.FindResult) map[string]any {
	d := map[string]any{"verdict": fr.Verdict, "tried": fr.Tried}
	if len(fr.Candidates) > 0 {
		d["candidates"] = fr.Candidates
	}
	if fr.Partial {
		d["partial"] = true
	}
	if fr.Mismatch != "" {
		d["mismatch"] = fr.Mismatch
	}
	return d
}

// waitURL reads the active tab's address until it matches want or the step's time is up.
func (r *replayRunner) waitURL(ctx context.Context, want string) (string, error) {
	deadline := time.Now().Add(r.timeout)
	var got string
	for {
		sn, err := r.a.svc.Use(ctx, CallerOf(ctx, r.c), r.ref, session.Read, func(_ context.Context, b *runtime.Browser) error {
			got = tabURL(b, "")
			return nil
		})
		r.notices = append(r.notices, sessionNotices(sn)...)
		switch {
		case err != nil && action.CodeOf(err) == session.CodePaused:
			return "", pausedErr("", action.AsError(err))
		case err != nil && ctx.Err() != nil:
			return "", action.Cancelled()
		case err != nil:
			return "", action.Wrap(err, replay.CodeStepFailed, action.AsError(err).Message, action.AsError(err).Hint)
		}
		if sameURL(got, want) || !time.Now().Add(200*time.Millisecond).Before(deadline) {
			return got, nil
		}
		t := time.NewTimer(200 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", action.Cancelled()
		case <-t.C:
		}
	}
}

// sameURL compares an address with an expected one by scheme, host and path (a trailing slash
// aside).
func sameURL(got, want string) bool {
	g := replay.NormalURL(got)
	if g == "" {
		return false
	}
	return strings.TrimSuffix(g, "/") == strings.TrimSuffix(replay.NormalURL(want), "/")
}

func displayURL(u string) string {
	if u == "" {
		return "no page"
	}
	return clip(u, 200)
}

// stepErr turns a failed step into the run's error: a pause, a refused secret, or the step's own
// failure, each naming the step.
// actState says whether a failed step reached the page.
type actState int

const (
	notActed     actState = iota // refused before any input or request was sent
	acted                        // it ran
	mayHaveActed                 // it was sent and failed on the way: it may have taken effect
)

// refusedBefore are the errors a step tool returns before it sends any input or request: its
// arguments, the tool filter, the session's lease, the element's actionability checks and the
// secret rules are all checked first.
var refusedBefore = map[action.Code]bool{
	tools.CodeInvalidParams: true, tools.CodeUnknownTool: true, tools.CodeToolDisabled: true, tools.CodeHumanOnly: true,
	tools.CodeNotImplemented: true, action.CodeInvalidArgs: true,
	session.CodeNotFound: true, session.CodeLeased: true, session.CodeNameInvalid: true, session.CodeShuttingDown: true,
	action.CodeElementNotFound: true, action.CodeAmbiguousTarget: true, action.CodeStaleRef: true, action.CodeNotVisible: true,
	action.CodeNotEnabled: true, action.CodeElementCovered: true, action.CodeNotEditable: true, action.CodeNotASelect: true,
	action.CodeOptionNotFound: true, action.CodeNotCheckable: true, action.CodeKeyUnknown: true, action.CodeSelectAllRefused: true,
	action.CodeDialogOpen: true, action.CodeTabHidden: true,
	vault.CodeUnknown: true, vault.CodeDomainDenied: true, vault.CodeFrameDenied: true, vault.CodeInsecureOrigin: true,
	vault.CodeSessionDenied: true, vault.CodeAgentDenied: true, vault.CodePlaceholderNotAllowed: true,
	vault.CodePlaceholderInvalid: true, vault.CodeKindMismatch: true, vault.CodeTargetNotEditable: true,
}

// stateOf classifies a failed step: a wait never acts; otherwise only errors known to come
// before any input or request say it did not act, and anything else (a timeout, a pause or a
// cancel that cut it short, a failed check after typing) may have.
func stateOf(st *replay.Step, res *tools.Result) actState {
	if st.Tool == "wait" {
		return notActed
	}
	if res.Error != nil && refusedBefore[res.Error.Code] {
		return notActed
	}
	return mayHaveActed
}

func stepErr(st *replay.Step, res *tools.Result) error {
	e := res.Error
	if e == nil {
		e = action.New(tools.CodeInternal, "the step failed", "")
	}
	switch {
	case e.Code == session.CodePaused:
		return pausedErr(st.ID, e)
	case strings.HasPrefix(string(e.Code), "SECRET_"):
		return action.New(replay.CodeSecretDenied, fmt.Sprintf("step %s: %s (%s)", st.ID, e.Message, e.Code), e.Hint)
	}
	return action.New(replay.CodeStepFailed, fmt.Sprintf("step %s (%s) failed: %s (%s)", st.ID, st.Describe(), e.Message, e.Code), e.Hint)
}

func causeOf(res *tools.Result) map[string]any {
	if res.Error == nil {
		return nil
	}
	return map[string]any{"code": string(res.Error.Code), "message": res.Error.Message}
}

// wallOf returns a step result's wall, if it landed on one.
func wallOf(res *tools.Result) string {
	if m, ok := res.Data.(map[string]any); ok {
		if w, ok := m["wall"].(map[string]any); ok {
			if k, ok := w["kind"].(string); ok && k != "" {
				return k
			}
			return "a wall"
		}
	}
	for _, n := range res.Notices {
		if strings.HasPrefix(n.Type, "stealth.wall") && n.Type != "stealth.wall_cleared" {
			return clip(n.Text, 160)
		}
	}
	return ""
}

// maxRemaining bounds the steps listed after a failure.
const maxRemaining = 20

// fail ends the run at step i with err. acted says the step's tool call ran (the failure is in
// what it led to).
func (r *replayRunner) fail(ctx context.Context, st *replay.Step, i int, err error, extra map[string]any, state actState) (*tools.Result, error) {
	e := action.AsError(err)
	if e == nil {
		e = action.New(tools.CodeInternal, "the run failed", "")
	}
	if e.Code == action.CodeCancelled {
		e = action.Cancelled()
	}
	if e.Code == replay.CodePaused && !strings.HasPrefix(e.Message, "step ") {
		e = action.New(e.Code, fmt.Sprintf("step %s: %s", st.ID, e.Message), e.Hint)
	}
	if state != notActed || r.ok > 0 {
		// Something ran: the page is not where the script starts any more. The agent goes on by
		// hand from what it sees, never by sending the script (or the failed step) again.
		msg := e.Message
		if state == mayHaveActed {
			msg += " (the step was sent and may have taken effect)"
		}
		e = action.New(e.Code, msg, "Steps already ran: look at the page (snapshot) first, then go on by hand with the remaining steps; do not run the script again from the start.")
	}
	info := map[string]any{"run": r.run, "name": r.s.Name, "step": st.ID, "tool": st.Tool, "desc": st.Describe(),
		"steps": len(r.s.Steps), "steps_ok": r.ok, "acted": state != notActed, "ms": time.Since(r.start).Milliseconds(), "source": r.where}
	if state == mayHaveActed {
		info["may_have_acted"] = true
	}
	for k, v := range extra {
		if v != nil {
			info[k] = v
		}
	}
	if len(r.healed) > 0 {
		info["healed"] = r.healed
	}
	var rest []string
	from := i
	if state != notActed {
		from = i + 1 // a step that ran, or may have, is never offered again
	}
	for _, s := range r.s.Steps[from:] {
		if len(rest) == maxRemaining {
			rest = append(rest, fmt.Sprintf("… %d more", len(r.s.Steps)-from-maxRemaining))
			break
		}
		rest = append(rest, s.ID+" "+s.Describe())
	}
	info["remaining"] = rest
	r.publish(replay.EventFailed, map[string]any{"run": r.run, "name": r.s.Name, "step": st.ID, "code": string(e.Code), "steps_ok": r.ok})
	out := &tools.Result{Error: action.New(e.Code, e.Message, e.Hint), Data: map[string]any{"replay": info},
		Notices: dedupeNotices(r.notices), Changed: r.ok > 0 || state != notActed}
	if r.last != nil {
		out.Session, out.Tab, out.URL, out.Title = r.last.Session, r.last.Tab, r.last.URL, r.last.Title
	} else if r.ref != "" {
		out.Session = r.ref
	}
	return r.a.finish(ctx, r.c, out, nil, nil)
}

// publish puts a replay event on the bus, masked.
func (r *replayRunner) publish(typ string, data map[string]any) {
	id := ""
	if r.ref != "" {
		if ss := r.a.svc.Manager().Lookup(r.ref); ss != nil {
			id = ss.ID()
		}
	}
	if id == "" && r.last != nil && r.last.Session != "" {
		if ss := r.a.svc.Manager().Lookup(r.last.Session); ss != nil {
			id = ss.ID()
		}
	}
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	b = r.a.svc.MaskBytes(b)
	if !json.Valid(b) {
		return
	}
	if id == "" || !r.a.holds(id, r.owner) {
		// No session of the caller's to file it under yet: kept until a step gives it one.
		if len(r.pending) < 4 {
			r.pending = append(r.pending, events.Event{Type: typ, Data: b})
		}
		return
	}
	for _, e := range r.pending {
		e.Session = id
		r.a.svc.Bus().Publish(e)
	}
	r.pending = nil
	r.a.svc.Bus().Publish(events.Event{Session: id, Type: typ, Data: b})
}

// dedupeNotices keeps one of each notice, at most 20.
func dedupeNotices(ns []tools.Notice) []tools.Notice {
	var out []tools.Notice
	seen := map[string]bool{}
	for _, n := range ns {
		k := n.Type + "\x00" + n.Tab + "\x00" + n.Text
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, n)
		if len(out) == 20 {
			break
		}
	}
	return out
}
