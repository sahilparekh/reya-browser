package agent

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/stealth/pace"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// wallGraceMax bounds how long one call waits for a bot check that often clears by itself.
const wallGraceMax = 10 * time.Second

type paceKey struct{}

// withPace carries a call's pacing override. Only standard and strict are accepted; the
// session's pacer decides whether either is slower than its own.
func withPace(ctx context.Context, level string) context.Context {
	switch pace.Level(level) {
	case pace.LevelStandard, pace.LevelStrict:
		return context.WithValue(ctx, paceKey{}, pace.Level(level))
	}
	return ctx
}

func paceOverride(ctx context.Context) pace.Level {
	l, _ := ctx.Value(paceKey{}).(pace.Level)
	return l
}

// pace waits for the session's per-site budget before a call that reaches target's site. target
// is read as navigation reads it (an address without a scheme is https).
func (a *Agent) pace(ctx context.Context, b *runtime.Browser, target string, kind pace.Kind) (*tools.Notice, error) {
	n, err := b.Pace(ctx, page.NormalizeURL(target), kind, paceOverride(ctx))
	if err != nil || n == nil {
		return nil, err
	}
	return &tools.Notice{Type: n.Type, Text: n.Text}, nil
}

// tabURL returns the address of a tab ("" when unknown).
func tabURL(b *runtime.Browser, tab string) string {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	if ti, err := b.Tabs.Tab(tab); err == nil {
		return ti.URL
	}
	return ""
}

// checkWall looks at tab when a new main-frame document arrived there since seq: if the page is
// a bot check, a CAPTCHA, a sign-in wall, a block or a rate limit, the result says so and the
// session's event log gets a stealth.wall event. A check that usually clears by itself is given
// its grace period first. Nothing here acts on the page.
func (a *Agent) checkWall(ctx context.Context, b *runtime.Browser, r *tools.Result, tab string, seq uint64, requested string) {
	if r == nil || tab == "" {
		return
	}
	requested = page.NormalizeURL(requested)
	// Everything said about the page goes through the page's full scrub (whole values and the
	// pieces of typed ones) as well as the output masker.
	mask := a.svc.Mask
	if pg, _, err := b.Page(tab); err == nil {
		mask = func(s string) string { return a.svc.Mask(pg.Mask(s)) }
	}
	v, url, ok := a.classify(ctx, b, tab, seq, requested)
	if !ok || !v.Wall() {
		return
	}
	if v.Next == pace.NextRecheck {
		grace := min(max(v.Grace, time.Second), wallGraceMax)
		t := time.NewTimer(grace)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
		if ctx.Err() == nil {
			again, againURL, ok := a.classify(ctx, b, tab, seq, requested)
			if ok && !again.Wall() {
				r.Notices = append(r.Notices, tools.Notice{Type: "stealth.wall_cleared", Tab: tab,
					Text: mask(fmt.Sprintf("A bot check on %s cleared by itself after %s; take a fresh snapshot before acting.", hostOf(againURL), grace))})
				r.Changed = true
				return
			}
			if ok {
				v, url = again, againURL
			}
		}
		// Still there after its grace period: a person takes over.
		v.Next = pace.NextHandoff
	}
	n := v.Notice(url)
	if n == nil {
		return
	}
	next := map[pace.Next]string{
		pace.NextHandoff: "hand the browser to a human",
		pace.NextLogin:   "ask the user to sign in",
		pace.NextBackoff: "wait, then try again later",
		pace.NextStop:    "stop and tell the user",
	}[v.Next]
	text := fmt.Sprintf("%s [%s, confidence %.2f; evidence: %s; next: %s]", n.Text, v.Kind, v.Confidence,
		strings.Join(v.Evidence, "; "), next)
	r.Notices = append(r.Notices, tools.Notice{Type: n.Type, Tab: tab, Text: mask(text)})
	data := maskData(maps.Clone(n.Data), mask)
	data["next"] = string(v.Next)
	data["action"] = next
	// The wall goes into the session's event log before anything else happens and before the
	// call returns: an agent told about it here finds it in the log, and a pause that follows
	// (which may hide what comes after it from agents) cannot hide the wall that caused it.
	evSeq := b.ReportWall(tab, data)
	out := maps.Clone(data)
	if evSeq > 0 {
		out["event_seq"] = evSeq
	}
	if v.Next == pace.NextHandoff && a.svc.Config().Walls.OnDetect == "pause" {
		// walls.on_detect = pause: the service hands the session to a person. The call that found
		// the wall finishes; the next driving call is refused, and the agent is told (a
		// session.paused notice on this result).
		reason := fmt.Sprintf("%s on %s needs a person; solve it in the browser window, then resume the session", v.Kind, hostOf(url))
		info, _, err := a.svc.Manager().Pause(ctx, session.Caller{Owner: "service"}, b.Session().ID(),
			session.PauseRequest{By: session.PauseByAuto, Kind: session.PauseWall, Reason: mask(reason), Leave: true})
		if err == nil {
			out["paused"] = info.ID
			out["action"] = "the session is paused for a person; wait for session.resumed"
		}
	}
	switch m := r.Data.(type) {
	case nil:
		r.Data = map[string]any{"wall": out}
	case map[string]any:
		m["wall"] = out
	}
}

// maskData masks every string in d, in nested maps and lists too.
func maskData(d map[string]any, mask func(string) string) map[string]any {
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return mask(x)
		case []string:
			out := make([]string, len(x))
			for i, s := range x {
				out[i] = mask(s)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = walk(e)
			}
			return out
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, e := range x {
				out[k] = walk(e)
			}
			return out
		}
		return v
	}
	if d == nil {
		d = map[string]any{}
	}
	for k, v := range d {
		d[k] = walk(v)
	}
	return d
}

// classify observes tab once: the latest document answer (when it is newer than seq), the
// rendered page read without page script, and the address the agent asked for.
func (a *Agent) classify(ctx context.Context, b *runtime.Browser, tab string, seq uint64, requested string) (pace.Verdict, string, bool) {
	d, ok := b.LastDocument(tab)
	if !ok || d.Seq <= seq {
		return pace.Verdict{}, "", false
	}
	pg, _, err := b.Page(tab)
	if err != nil {
		return pace.Verdict{}, "", false
	}
	fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	f, err := pg.Facts(fctx)
	if err != nil && f.URL == "" {
		return pace.Verdict{}, "", false
	}
	o := observation(d, f, requested)
	o.Mask = func(s string) string { return a.svc.Mask(pg.Mask(s)) }
	return pace.Classify(o), f.URL, true
}

// observation builds what the wall classifier looks at.
func observation(d runtime.Document, f page.Facts, requested string) pace.Observation {
	o := pace.Observation{URL: f.URL, RequestedURL: requested, Title: f.Title, Text: f.Text,
		FrameURLs: f.FrameURLs, ScriptURLs: f.ScriptURLs, PasswordField: f.PasswordField}
	if o.URL == "" {
		o.URL = d.URL
	}
	// The document answer belongs to this page only when the page did not move on since.
	if sameDoc(d.URL, o.URL) {
		o.Status, o.Header = d.Status, d.Header
	}
	return o
}

// sameDoc compares two addresses without their query and fragment (the recorder's copy of an
// address has sensitive query values redacted).
func sameDoc(a, b string) bool {
	cut := func(s string) string {
		if i := strings.IndexAny(s, "?#"); i >= 0 {
			return s[:i]
		}
		return s
	}
	return cut(a) == cut(b)
}

func hostOf(u string) string {
	if d := pace.Registrable(u); d != "" {
		return d
	}
	return u
}
