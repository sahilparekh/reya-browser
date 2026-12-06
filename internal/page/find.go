package page

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/runtime"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// Find looks for an element again from what was recorded when an action targeted it (a replay
// step's target). Each recorded way of finding it is tried, in a fixed order of strength:
//
//	testid      the element's test id attribute                       weight 3
//	role        its accessibility role and name                        weight 3
//	label       the text of its label, or its aria-label               weight 2
//	placeholder its placeholder                                         weight 2
//	name        its name attribute                                      weight 2
//	selector    the selector the agent gave, when it gave one           weight 2
//	css         the recorded CSS path (weight 1 when it was not unique)  weight 2
//	text        its own text (weight 1 when it was not unique)          weight 2
//	xpath       the recorded XPath                                      weight 1
//
// A way that finds exactly one visible element votes for it with its weight; one that finds
// several or none does not vote. The element with the most votes wins when it has at least 3
// (or every vote the query could give, when that is less) and at least 1.5 times the votes of
// the next one. The verdict is "exact" when the strongest way the query had agrees with the
// winner, "fallback" when the winner was found by weaker ways only, and otherwise "ambiguous" or
// "not_found", with the closest candidates given refs so an agent can act on one.
//
// Everything in the page runs in our isolated world and only reads: attribute values and text
// are compared as strings (no selector is built from them), the CSS path and XPath are used only
// after the caller checked they have the recorder's shape, and the script stops when its time
// budget is spent, scanning a bounded number of elements per way.
func (p *Page) Find(ctx context.Context, q FindQuery) (*FindResult, error) {
	ctx, unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := p.lookGuard(ctx); err != nil {
		return nil, err
	}
	if open, _ := p.dialogOpen(); open {
		return nil, action.New(action.CodeDialogOpen, "a JavaScript dialog is open", "Answer it with the dialog tool first.")
	}
	text := q.Text
	if q.domQuery() && p.o.ScriptGuard != nil && p.o.ScriptGuard(ctx) != nil {
		// The evaluate guard is up: labels, aria-labels, placeholders and text are compared
		// with what the script holds (text may be cut short to its start), and an XPath can
		// test anything, so whether they match could spell out a secret the page holds (see
		// selguard.go). They are left out. The test id and the name attribute stay: they are
		// compared whole, and are among the attributes selguard.go lets a selector compare
		// whole; so do the role (compared masked), a CSS path that passes the selector check
		// and the selector (checked by resolve).
		q.Label, q.AriaLabel, q.Placeholder, q.Text, q.XPath = "", "", "", "", ""
		if cssUnsafe(q.CSS) != "" {
			q.CSS = ""
		}
	}
	f := &finder{p: p, q: q, text: text, res: &FindResult{Primary: q.primary()}}
	if err := f.run(ctx); err != nil {
		return nil, err
	}
	return f.res, nil
}

// FindQuery is what was recorded about an element.
type FindQuery struct {
	// Role and Name are the element's accessibility role and name.
	Role, Name string
	// Selector is the selector the agent gave the action (css=…, text=…, a bare CSS selector …),
	// when it did not use an @ref.
	Selector string
	// Tag is the element's name (button, input …).
	Tag string
	// TestAttr and TestValue are its test id attribute (data-testid, data-test, data-qa or
	// data-cy) and value.
	TestAttr, TestValue string
	// Label, AriaLabel, Placeholder and NameAttr are the text of its label and its aria-label,
	// placeholder and name attributes. Text is its own text; a value cut short ends with "…".
	Label, AriaLabel, Placeholder, NameAttr, Text string
	// TextUnique and CSSUnique say whether the text and the CSS path matched one element when
	// they were recorded.
	TextUnique, CSSUnique bool
	// CSS and XPath are the recorded paths; the caller checks their shape.
	CSS, XPath string
	// Shadow is the chain of open shadow hosts the element was in, outermost first.
	Shadow []ShadowHost
	// InFrame says the element was in a frame: only the role and the selector are used, and
	// only in a frame of FrameOrigin (scheme://host[:port]). Otherwise only the top document
	// counts.
	InFrame     bool
	FrameOrigin string
}

// ShadowHost is a shadow host: its element name and its id as CSS.escape writes it.
type ShadowHost struct {
	Tag string `json:"tag"`
	ID  string `json:"id,omitempty"`
}

// Strategy names, strongest first.
const (
	ByTestID      = "testid"
	ByRole        = "role"
	ByLabel       = "label"
	ByPlaceholder = "placeholder"
	ByName        = "name"
	BySelector    = "selector"
	ByCSS         = "css"
	ByText        = "text"
	ByXPath       = "xpath"
)

// FindOrder is the order strategies are tried and ranked in.
var FindOrder = []string{ByTestID, ByRole, ByLabel, ByPlaceholder, ByName, BySelector, ByCSS, ByText, ByXPath}

// Find verdicts.
const (
	VerdictExact     = "exact"
	VerdictFallback  = "fallback"
	VerdictAmbiguous = "ambiguous"
	VerdictNotFound  = "not_found"
)

// FindTry is how one strategy did.
type FindTry struct {
	Strategy string `json:"strategy"`
	// Matches is the number of visible elements it found (-1: it could not be tried).
	Matches int    `json:"matches"`
	Weight  int    `json:"weight,omitempty"`
	Note    string `json:"note,omitempty"`
	// Winner says it voted for the element found.
	Winner bool `json:"winner,omitempty"`
}

// FindResult is the outcome of Find.
type FindResult struct {
	// Ref and Desc are the element found (Verdict exact or fallback).
	Ref  string `json:"ref,omitempty"`
	Desc string `json:"desc,omitempty"`
	// Verdict is exact, fallback, ambiguous or not_found.
	Verdict string `json:"verdict"`
	// By are the strategies that voted for the element found; Primary is the strongest one the
	// query had.
	By      []string  `json:"by,omitempty"`
	Primary string    `json:"primary,omitempty"`
	Score   int       `json:"score,omitempty"`
	Tried   []FindTry `json:"tried"`
	// Candidates are elements an agent could act on instead (with refs), when nothing or more
	// than one element was found.
	Candidates []string `json:"candidates,omitempty"`
	// Partial says the page script ran out of its time budget, so some strategies saw only part
	// of the page.
	Partial bool `json:"partial,omitempty"`
	// Mismatch says why the element the votes pointed at was not taken: what was recorded about
	// it (its role, name or text) does not fit it now.
	Mismatch string `json:"mismatch,omitempty"`
}

// Found reports whether an element was found.
func (r *FindResult) Found() bool {
	return r != nil && (r.Verdict == VerdictExact || r.Verdict == VerdictFallback) && r.Ref != ""
}

func (q FindQuery) weight(s string) int {
	switch s {
	case ByTestID, ByRole:
		return 3
	case ByLabel, ByPlaceholder, ByName, BySelector:
		return 2
	case ByCSS:
		if q.CSSUnique {
			return 2
		}
		return 1
	case ByText:
		if q.TextUnique {
			return 2
		}
		return 1
	case ByXPath:
		return 1
	}
	return 0
}

// has reports whether the query can use a strategy.
func (q FindQuery) has(s string) bool {
	dom := !q.InFrame
	switch s {
	case ByTestID:
		return dom && q.TestAttr != "" && q.TestValue != ""
	case ByRole:
		return q.Role != "" && q.Name != ""
	case ByLabel:
		return dom && (q.Label != "" || q.AriaLabel != "") && q.Tag != ""
	case ByPlaceholder:
		return dom && q.Placeholder != "" && q.Tag != ""
	case ByName:
		return dom && q.NameAttr != "" && q.Tag != ""
	case BySelector:
		return q.Selector != ""
	case ByCSS:
		return dom && q.CSS != ""
	case ByText:
		return dom && strings.TrimSpace(strings.TrimSuffix(q.Text, "…")) != "" && q.Tag != ""
	case ByXPath:
		return dom && q.XPath != "" && len(q.Shadow) == 0
	}
	return false
}

// domQuery reports whether the query has anything for the DOM strategies.
func (q FindQuery) domQuery() bool {
	return q.TestValue != "" || q.Label != "" || q.AriaLabel != "" || q.Placeholder != "" || q.NameAttr != "" ||
		q.Text != "" || q.CSS != "" || q.XPath != ""
}

func (q FindQuery) primary() string {
	for _, s := range FindOrder {
		if q.has(s) {
			return s
		}
	}
	return ""
}

// family names the recorded fact a strategy is built from (see Vote.Family).
func (q FindQuery) family(s string) string {
	switch s {
	case ByTestID:
		return "attr:" + q.TestAttr
	case ByName:
		return "attr:name"
	case ByLabel:
		return "attr:aria-label"
	case ByText:
		return "text"
	case ByRole:
		return "role"
	case ByCSS:
		return cssFamily(q.CSS)
	case ByXPath:
		return xpathFamily(q.XPath)
	case BySelector:
		t := strings.TrimSpace(q.Selector)
		low := strings.ToLower(t)
		switch {
		case strings.HasPrefix(low, "text="):
			return "text"
		case strings.HasPrefix(low, "role="):
			return "role"
		case strings.HasPrefix(low, "xpath="):
			return xpathFamily(strings.TrimSpace(t[6:]))
		case strings.HasPrefix(t, "/"):
			return xpathFamily(t)
		case strings.HasPrefix(low, "css="):
			return cssFamily(strings.TrimSpace(t[4:]))
		}
		return cssFamily(t)
	}
	return s
}

// cssFamily: a path whose last step names the element by an attribute (#id, [data-testid=…],
// [name=…], [aria-label=…]) is that attribute; any other path is a structural one.
func cssFamily(css string) string {
	last := css
	if i := strings.LastIndex(css, " > "); i >= 0 {
		last = css[i+3:]
	}
	if strings.HasPrefix(last, "#") {
		return "attr:id"
	}
	if i := strings.Index(last, "["); i >= 0 {
		if j := strings.IndexAny(last[i:], "=]"); j > 0 {
			if a := strings.TrimSpace(last[i+1 : i+j]); a != "type" {
				return "attr:" + strings.TrimRight(a, "^$*~|")
			}
		}
	}
	return "path"
}

// xpathFamily: //*[@attr=…] and //tag[@name=…] are that attribute, //tag[normalize-space()=…]
// is the text, and anything longer is a structural path.
func xpathFamily(x string) string {
	switch {
	case strings.Contains(x, "]/"):
		return "path"
	case strings.HasPrefix(x, "//") && strings.Contains(x, "[normalize-space()="):
		return "text"
	case strings.HasPrefix(x, "//") && strings.Contains(x, "[@"):
		a := x[strings.Index(x, "[@")+2:]
		if j := strings.IndexAny(a, "=]"); j > 0 {
			return "attr:" + a[:j]
		}
	}
	return "path"
}

// Vote is one strategy's outcome for Decide: the candidates it matched (when it matched one or
// more) and how many visible elements it found in all.
type Vote struct {
	Strategy string
	Weight   int
	Matches  int
	// Cands are candidate ids, Matches of them at most.
	Cands []string
	Note  string
	// Family groups strategies built from the same recorded fact (a test id, and the CSS path
	// and XPath made from it): a family counts once, with its strongest weight. Empty means a
	// family of its own.
	Family string
}

// Decision is what Decide found.
type Decision struct {
	Winner  string
	Verdict string
	By      []string
	Score   int
	// Ranked are the candidates with any vote, best first.
	Ranked []string
}

// Decide picks the element the votes point at (see Find). primary is the strongest strategy the
// query had.
func Decide(votes []Vote, primary string) Decision {
	// Per family: the most it could give, and the most it gives each candidate.
	famMax := map[string]int{}
	famFor := map[string]map[string]int{}
	by := map[string][]string{}
	multi := false
	for _, v := range votes {
		if v.Matches < 0 {
			continue
		}
		fam := v.Family
		if fam == "" {
			fam = "=" + v.Strategy
		}
		famMax[fam] = max(famMax[fam], v.Weight)
		if v.Matches > 1 {
			multi = true
		}
		if v.Matches == 1 && len(v.Cands) == 1 {
			c := v.Cands[0]
			if famFor[fam] == nil {
				famFor[fam] = map[string]int{}
			}
			famFor[fam][c] = max(famFor[fam][c], v.Weight)
			by[c] = append(by[c], v.Strategy)
		}
	}
	available := 0
	for _, w := range famMax {
		available += w
	}
	score := map[string]int{}
	for _, m := range famFor {
		for c, w := range m {
			score[c] += w
		}
	}
	ranked := make([]string, 0, len(score))
	for c := range score {
		ranked = append(ranked, c)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if score[ranked[i]] != score[ranked[j]] {
			return score[ranked[i]] > score[ranked[j]]
		}
		return ranked[i] < ranked[j]
	})
	d := Decision{Ranked: ranked, Verdict: VerdictNotFound}
	if len(ranked) == 0 {
		if multi {
			d.Verdict = VerdictAmbiguous
		}
		return d
	}
	top, second := score[ranked[0]], 0
	if len(ranked) > 1 {
		second = score[ranked[1]]
	}
	d.Score = top
	switch {
	case top < min(3, available):
		// Too little agrees on any one element.
		if len(ranked) > 1 || multi {
			d.Verdict = VerdictAmbiguous
		}
		return d
	case second > 0 && top*2 < second*3:
		d.Verdict = VerdictAmbiguous
		return d
	}
	d.Winner, d.By = ranked[0], by[ranked[0]]
	d.Verdict = VerdictFallback
	for _, s := range d.By {
		if s == primary {
			d.Verdict = VerdictExact
		}
	}
	return d
}

// finder runs one Find.
type finder struct {
	p   *Page
	q   FindQuery
	res *FindResult
	// text is the recorded text, kept for checking the element found when the evaluate guard
	// left the text strategy out of q.
	text string

	tree  *snapshot.Tree
	cands []*findCand
	// passed are the candidates handed to the page script as objects, in order.
	passed []*findCand
	// sig is the page script's report, which a later pick must see again; picked is what the
	// pick returned.
	sig    string
	picked runtime.RemoteObjectID
}

// findCand is an element a strategy found.
type findCand struct {
	id   string
	node *snapshot.Node // from the accessibility tree
	h    *handle        // from the selector
	obj  runtime.RemoteObjectID
	js   int // index in the page script's list, -1 when not there
}

func (f *finder) add(c *findCand) *findCand {
	for _, o := range f.cands {
		if o.id == c.id {
			if o.h == nil {
				o.h = c.h
			}
			if o.node == nil {
				o.node = c.node
			}
			return o
		}
	}
	f.cands = append(f.cands, c)
	return c
}

func keyID(k snapshot.NodeKey) string {
	return "k:" + k.FrameID + "/" + k.LoaderID + "/" + strconv.FormatInt(k.Backend, 10)
}

// maxRoleObjects bounds the accessibility matches handed to the page script.
const maxRoleObjects = 8

func (f *finder) run(ctx context.Context) error {
	p, q := f.p, f.q
	main := string(p.t.ID())
	votes := map[string]*Vote{}
	vote := func(s string) *Vote {
		v := &Vote{Strategy: s, Weight: q.weight(s), Family: q.family(s)}
		votes[s] = v
		return v
	}
	// The accessibility tree: the role strategy, the frame each element is in, and what the
	// element found is now (its role and name), to check it against what was recorded.
	if q.has(ByRole) || q.InFrame || q.Role != "" || q.Name != "" || q.Text != "" {
		t, err := p.capture(ctx)
		if err != nil {
			return err
		}
		f.tree = t
	}
	// role: the accessibility tree, which reaches frames and closed shadow roots; only elements
	// of the recorded frame count (the top document, or a frame of the recorded origin).
	if q.has(ByRole) {
		v := vote(ByRole)
		f.tree.Walk(func(n *snapshot.Node) {
			if n.Key.IsZero() || !n.Visible || !f.frameOK(n.Key.FrameID) {
				return
			}
			if !strings.EqualFold(snapshot.DisplayRole(n), q.Role) && !strings.EqualFold(n.Role, q.Role) {
				return
			}
			if !p.nameMatch(n.Name, snapshot.CleanName(q.Name), func(got, want string) bool { return got == want }) {
				return
			}
			v.Matches++
			if len(v.Cands) < maxRoleObjects {
				c := f.add(&findCand{id: keyID(n.Key), node: n, js: -1})
				v.Cands = append(v.Cands, c.id)
			}
		})
	}
	// selector: resolved as the tools resolve a target.
	if q.has(BySelector) {
		v := vote(BySelector)
		sp, err := parseTarget(q.Selector, -1)
		if err != nil || sp.kind == kindRef {
			v.Matches = -1
			v.Note = "not a selector"
		} else {
			h, err := p.resolve(ctx, sp)
			switch {
			case err == nil && h != nil && !f.frameOK(h.key.FrameID):
				v.Matches = 0
				v.Note = "only in another frame"
			case err == nil && h != nil:
				v.Matches = 1
				c := f.add(&findCand{id: keyID(h.key), h: h, obj: h.obj, js: -1})
				v.Cands = []string{c.id}
			case action.CodeOf(err) == action.CodeAmbiguousTarget:
				v.Matches = 2
				v.Note = "several elements"
			case action.CodeOf(err) == action.CodeElementNotFound || errors.Is(err, errNoNode) || action.CodeOf(err) == action.CodeInvalidArgs:
				v.Matches = 0
			case err != nil:
				if ctx.Err() != nil {
					return ctx.Err()
				}
				v.Matches = -1
				v.Note = p.clip(action.AsError(err).Message, 120)
			}
		}
	}
	// The DOM strategies, in one bounded call into our isolated world of the top frame.
	dom := false
	for _, s := range []string{ByTestID, ByLabel, ByPlaceholder, ByName, ByCSS, ByText, ByXPath} {
		if q.has(s) {
			dom = true
		}
	}
	if dom {
		if err := f.domStrategies(ctx, main, vote); err != nil {
			return err
		}
	}
	var list []Vote
	for _, s := range FindOrder {
		if v, ok := votes[s]; ok {
			list = append(list, *v)
		}
	}
	d := Decide(list, f.res.Primary)
	f.res.Verdict, f.res.By, f.res.Score = d.Verdict, d.By, d.Score
	for _, v := range list {
		t := FindTry{Strategy: v.Strategy, Matches: v.Matches, Weight: v.Weight, Note: v.Note}
		for _, c := range v.Cands {
			if v.Matches == 1 && c == d.Winner && d.Winner != "" {
				t.Winner = true
			}
		}
		f.res.Tried = append(f.res.Tried, t)
	}
	if d.Winner != "" {
		h, err := f.handleOf(ctx, f.byID(d.Winner))
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			f.res.Verdict = VerdictNotFound
			f.res.By = nil
			return nil
		}
		if why := f.contradicts(h); why != "" {
			// A wrong click is worse than a stop: the element the votes point at is not the one
			// recorded, so it is offered as a candidate, never acted on.
			f.res.Verdict, f.res.By, f.res.Mismatch = VerdictNotFound, nil, why
			f.res.Candidates = []string{h.desc()}
			return nil
		}
		f.res.Ref, f.res.Desc = h.label(), h.desc()
		return nil
	}
	f.res.Candidates = f.candidates(ctx, d.Ranked)
	return nil
}

// frameOK reports whether an element of frame id may be the recorded one: the top document when
// none was recorded, else a frame (not the top) whose document has the recorded origin.
func (f *finder) frameOK(id string) bool {
	main := string(f.p.t.ID())
	if !f.q.InFrame {
		return id == main
	}
	if id == main || f.q.FrameOrigin == "" || f.tree == nil {
		return false
	}
	for _, d := range f.tree.Docs {
		if d.FrameID == id {
			return originOf(d.URL) == f.q.FrameOrigin
		}
	}
	return false
}

// originOf returns scheme://host[:port] of an address, or "".
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// contradicts says why the element found cannot be the recorded one ("" when it fits): it is in
// another frame, or its role, its name or (when no role was recorded) its text differs from
// what was recorded. Its current role and name come from the accessibility tree when the element
// is in it, else from the element itself.
func (f *finder) contradicts(h *handle) string {
	q := f.q
	if !f.frameOK(h.key.FrameID) {
		return "the element found is in another frame"
	}
	role, name := h.role, h.name
	if f.tree != nil {
		if n := f.tree.Find(func(n *snapshot.Node) bool {
			return n.Key.Backend == h.key.Backend && n.Key.FrameID == h.key.FrameID
		}); n != nil {
			role, name = snapshot.DisplayRole(n), f.p.seenName(n.Name)
			if q.Role != "" && strings.EqualFold(n.Role, q.Role) {
				role = q.Role
			}
		}
	}
	if q.Role != "" && !strings.EqualFold(role, q.Role) {
		return fmt.Sprintf("the element found is a %s, not the recorded %s", clip(role, 40), clip(q.Role, 40))
	}
	want, what := q.Name, "name"
	if want == "" && q.Role == "" {
		want, what = f.text, "text"
	}
	// name is masked (as the agent is shown it), and so is what was recorded.
	if want != "" && !sameName(name, want) {
		return fmt.Sprintf("the element found is named %q, not the recorded %s %q", clip(name, 60), what, clip(want, 60))
	}
	return ""
}

// sameName compares an accessible name with a recorded one (whitespace folded, case ignored; a
// recorded value cut short with "…" matches its start).
func sameName(got, want string) bool {
	g := strings.ToLower(strings.Join(strings.Fields(snapshot.CleanName(got)), " "))
	w := strings.ToLower(strings.Join(strings.Fields(snapshot.CleanName(want)), " "))
	if p, ok := strings.CutSuffix(w, "…"); ok {
		return strings.HasPrefix(g, strings.TrimSpace(p))
	}
	return g == w
}

func (f *finder) byID(id string) *findCand {
	for _, c := range f.cands {
		if c.id == id {
			return c
		}
	}
	return nil
}

// handleOf gives a candidate a ref.
func (f *finder) handleOf(ctx context.Context, c *findCand) (*handle, error) {
	p := f.p
	switch {
	case c == nil:
		return nil, errNoNode
	case c.h != nil:
		return c.h, nil
	case c.node != nil:
		sess := p.sessionByID(c.node.SessionID)
		if sess == nil {
			return nil, errNoNode
		}
		obj, err := p.resolveNode(ctx, sess, c.node.Key)
		if err != nil {
			return nil, err
		}
		ref := p.reg.Assign(c.node, 0)
		return &handle{ref: ref, key: c.node.Key, sess: sess, role: snapshot.DisplayRole(c.node),
			name: p.seenName(c.node.Name), obj: obj}, nil
	case c.js >= 0:
		obj, err := f.pick(ctx, c.js)
		if err != nil {
			return nil, err
		}
		return p.handleForObject(ctx, p.s, "", obj)
	}
	return nil, errNoNode
}

// candidates describes up to three elements an agent could act on instead: the ones that got
// votes, else accessibility nodes of the same role with a similar name.
func (f *finder) candidates(ctx context.Context, ranked []string) []string {
	var out []string
	for _, id := range ranked {
		if len(out) == 3 {
			return out
		}
		if h, err := f.handleOf(ctx, f.byID(id)); err == nil {
			out = append(out, h.desc())
		}
	}
	if len(out) > 0 || f.tree == nil || f.q.Name == "" {
		return out
	}
	type scored struct {
		s float64
		n *snapshot.Node
	}
	var all []scored
	want := strings.ToLower(f.q.Name)
	f.tree.Walk(func(n *snapshot.Node) {
		if n.Key.IsZero() || !n.Visible || !n.Interactive || !f.frameOK(n.Key.FrameID) {
			return
		}
		if !strings.EqualFold(snapshot.DisplayRole(n), f.q.Role) && !strings.EqualFold(n.Role, f.q.Role) {
			return
		}
		if s := similarity(want, strings.ToLower(f.p.seenName(n.Name))); s > 0.2 {
			all = append(all, scored{s, n})
		}
	})
	sort.SliceStable(all, func(i, j int) bool { return all[i].s > all[j].s })
	for _, c := range all[:min(len(all), 3)] {
		ref := f.p.reg.Assign(c.n, 0)
		out = append(out, action.Describe(snapshot.RefLabel(ref), snapshot.DisplayRole(c.n), f.p.seenName(c.n.Name)))
	}
	return out
}

// findArgs is the page script's query.
type findArgs struct {
	Tag         string       `json:"tag,omitempty"`
	TestAttr    string       `json:"testAttr,omitempty"`
	TestValue   string       `json:"testValue,omitempty"`
	Label       string       `json:"label,omitempty"`
	Aria        string       `json:"aria,omitempty"`
	Placeholder string       `json:"placeholder,omitempty"`
	NameAttr    string       `json:"nameAttr,omitempty"`
	Text        string       `json:"text,omitempty"`
	CSS         string       `json:"css,omitempty"`
	XPath       string       `json:"xpath,omitempty"`
	Shadow      []ShadowHost `json:"shadow,omitempty"`
}

type findReport struct {
	N       int                    `json:"n"`
	S       map[string]findStratJS `json:"s"`
	Partial bool                   `json:"partial"`
	Scoped  bool                   `json:"scoped"`
	Sig     string                 `json:"sig"`
}

type findStratJS struct {
	N int   `json:"n"`
	I []int `json:"i"`
}

func (f *finder) query() findArgs {
	q := f.q
	a := findArgs{Tag: q.Tag, Shadow: q.Shadow}
	if q.has(ByTestID) {
		a.TestAttr, a.TestValue = q.TestAttr, q.TestValue
	}
	if q.has(ByLabel) {
		a.Label, a.Aria = q.Label, q.AriaLabel
	}
	if q.has(ByPlaceholder) {
		a.Placeholder = q.Placeholder
	}
	if q.has(ByName) {
		a.NameAttr = q.NameAttr
	}
	if q.has(ByText) {
		a.Text = q.Text
	}
	if q.has(ByCSS) {
		a.CSS = q.CSS
	}
	if q.has(ByXPath) {
		a.XPath = q.XPath
	}
	return a
}

// domStrategies runs the page script once and records the DOM strategies' votes. The elements the
// role and selector strategies found in the top frame go in as objects, so the script can tell
// when two strategies found the same element.
func (f *finder) domStrategies(ctx context.Context, main string, vote func(string) *Vote) error {
	p := f.p
	f.passed = nil
	for _, c := range f.cands {
		if len(f.passed) >= maxRoleObjects+1 {
			break
		}
		var key snapshot.NodeKey
		var sessID string
		switch {
		case c.node != nil:
			key, sessID = c.node.Key, c.node.SessionID
		case c.h != nil:
			key, sessID = c.h.key, string(c.h.sess.ID())
		}
		if key.FrameID != main || sessID != string(p.s.ID()) {
			continue
		}
		if c.obj == "" {
			obj, err := p.resolveNode(ctx, p.s, key)
			if err != nil {
				continue
			}
			c.obj = obj
		}
		c.js = len(f.passed)
		f.passed = append(f.passed, c)
	}
	var rep findReport
	if err := f.call(ctx, -1, "", &rep); err != nil {
		return err
	}
	f.res.Partial = rep.Partial
	f.sig = rep.Sig
	for _, s := range []string{ByTestID, ByLabel, ByPlaceholder, ByName, ByCSS, ByText, ByXPath} {
		if !f.q.has(s) {
			continue
		}
		v := vote(s)
		r, ok := rep.S[s]
		if !ok {
			v.Matches = -1
			v.Note = "not tried"
			if !rep.Scoped {
				v.Note = "the shadow root it was in was not found"
			}
			continue
		}
		v.Matches = r.N
		for _, i := range r.I {
			id := "d:" + strconv.Itoa(i)
			if i < len(f.passed) {
				id = f.passed[i].id
			} else {
				f.add(&findCand{id: id, js: i})
			}
			v.Cands = append(v.Cands, id)
		}
	}
	return nil
}

// call runs the page script; pick >= 0 returns that element of its list instead of the report,
// provided the page still gives the same report (sig).
func (f *finder) call(ctx context.Context, pick int, sig string, out *findReport) error {
	p := f.p
	w, err := p.o.Worlds.Isolated(ctx, p.s, cdproto.FrameID(p.t.ID()))
	if err != nil {
		return err
	}
	args := []any{f.query(), pick, sig}
	for _, c := range f.passed {
		args = append(args, c.obj)
	}
	res, err := p.callOnRaw(ctx, p.s, w.Handle, jsFind, args, pick < 0)
	if err != nil {
		return err
	}
	if pick >= 0 {
		if res == nil || res.ObjectID == "" {
			return errNoNode
		}
		f.picked = res.ObjectID
		return nil
	}
	if res == nil || len(res.Value) == 0 {
		return errors.New("page: the find script returned nothing")
	}
	return json.Unmarshal(res.Value, out)
}

// pick returns element i of the page script's list, when the page still gives the same report.
func (f *finder) pick(ctx context.Context, i int) (runtime.RemoteObjectID, error) {
	f.picked = ""
	if err := f.call(ctx, i, f.sig, nil); err != nil {
		return "", err
	}
	return f.picked, nil
}

// jsFind runs in our isolated world of the top frame: this is its global object, q the query,
// and the arguments after sig are elements other strategies found (they open its list). It
// returns, for each DOM strategy, how many visible elements match and the list positions of the
// first five, or (pick >= 0) element pick of the list when the report is still sig. It only
// reads, compares values as strings, and stops scanning when its time budget is spent.
const jsFind = `function(q,pick,sig){
const t0=performance.now(),BUDGET=40,late=()=>performance.now()-t0>BUDGET;
const doc=this.document,win=this;
const N=s=>String(s==null?'':s).replace(/\s+/g,' ').trim();
const C=[];for(let k=3;k<arguments.length;k++)C.push(arguments[k]);
const idx=el=>{let i=C.indexOf(el);if(i<0){C.push(el);i=C.length-1}return i};
const vis=el=>{try{if(!el.isConnected)return false;if(el.tagName==='INPUT'&&el.type==='file')return true;
 if(el.checkVisibility){if(!el.checkVisibility({opacityProperty:true,visibilityProperty:true}))return false}
 else{const cs=win.getComputedStyle(el);if(cs.visibility==='hidden'||cs.display==='none'||cs.opacity==='0')return false}
 const r=el.getBoundingClientRect();if(r.width*r.height<4)return false;
 if(r.right+win.scrollX<=0||r.bottom+win.scrollY<=0)return false;
 let x1=r.left,y1=r.top,x2=r.right,y2=r.bottom,k=0;
 for(let a=el.parentElement;a&&a!==doc.body&&a!==doc.documentElement&&k<12;a=a.parentElement,k++){const s=win.getComputedStyle(a);
  if(s.overflowX!=='visible'||s.overflowY!=='visible'){const b=a.getBoundingClientRect();
   if(s.overflowX!=='visible'){x1=Math.max(x1,b.left);x2=Math.min(x2,b.right)}if(s.overflowY!=='visible'){y1=Math.max(y1,b.top);y2=Math.min(y2,b.bottom)}
   if((x2-x1)*(y2-y1)<4||x2<=x1||y2<=y1)return false}}
 return true}catch(e){return false}};
const esc=s=>(win.CSS&&win.CSS.escape)?win.CSS.escape(s):String(s);
const ED=` + jsEditable + `;
const text=(n,max,nodes)=>{let s='',k=0;const w=doc.createTreeWalker(n,4);let x;
 while((x=w.nextNode())){if(++k>nodes)return{s:s,cut:true};const pe=x.parentElement;
  if(pe&&(pe.tagName==='TEXTAREA'||ED(pe)))continue;const v=x.nodeValue||'';
  if(s.length+v.length>max)return{s:s+v.slice(0,max-s.length),cut:true};s+=v}
 return{s:s,cut:false}};
let scope=doc,scoped=true;
for(const h of (q.shadow||[])){let found=null,k=0,seen=0;
 for(const el of scope.querySelectorAll(h.tag)){if(++seen>2000||late())break;
  if(h.id){const id=el.getAttribute('id');if(!id||esc(id)!==h.id)continue}
  if(el.shadowRoot){k++;found=el}}
 if(k!==1){scoped=false;break}scope=found.shadowRoot}
let partial=false;const S={};
const put=(name,list)=>{if(!list)return;let n=0;const I=[];for(const el of list){if(late()){partial=true;return}if(!vis(el))continue;n++;if(I.length<5)I.push(idx(el))}S[name]={n:n,i:I}};
const scan=(sel,max,ok)=>{const out=[];let seen=0;let all;try{all=scope.querySelectorAll(sel)}catch(e){return out}
 for(const el of all){if(++seen>max||late()){partial=true;return null}if(ok(el))out.push(el)}return out};
const tag=q.tag||'*';
if(scoped){
const TEST=['data-testid','data-test','data-qa','data-cy'];
if(q.testAttr&&TEST.indexOf(q.testAttr)>=0)put('testid',scan('['+q.testAttr+']',5000,el=>el.getAttribute(q.testAttr)===q.testValue&&(!q.tag||el.localName===q.tag)));
if(q.label||q.aria){const want=N(q.label),aw=N(q.aria),cut=want.endsWith('…'),pre=cut?want.slice(0,-1):want;
 put('label',scan(tag,3000,el=>{const a=el.getAttribute('aria-label');if(aw&&a&&N(a)===aw)return true;if(!pre)return false;
  try{if(!el.labels||!el.labels.length)return false;const l=N(text(el.labels[0],2000,500).s);return cut?l.startsWith(pre):l===want}catch(e){return false}}))}
if(q.placeholder){const want=N(q.placeholder);put('placeholder',scan(tag,3000,el=>{const v=el.getAttribute('placeholder');return v!=null&&N(v)===want}))}
if(q.nameAttr)put('name',scan(tag,3000,el=>el.getAttribute('name')===q.nameAttr));
if(q.css){let all=[];try{all=scope.querySelectorAll(q.css)}catch(e){}put('css',all.length>200?null:Array.from(all))}
if(q.text){let want=N(q.text);const cut=want.endsWith('…');if(cut)want=want.slice(0,-1).trim();want=want.slice(0,80);let chars=0;
 let over=false;const L=scan(tag,300,el=>{if(chars>50000){over=true;return false}const t=text(el,200,200);chars+=t.s.length;const v=N(t.s).slice(0,80);return cut?v.startsWith(want):v===want});
 if(over)partial=true;put('text',over?null:L)}
if(q.xpath&&scope===doc){let out=[];try{const r=doc.evaluate(q.xpath,doc,null,7,null);if(r.snapshotLength>200)out=null;else for(let k=0;k<r.snapshotLength;k++){const n=r.snapshotItem(k);if(n&&n.nodeType===1)out.push(n)}}catch(e){}put('xpath',out)}
}
const rep={n:C.length,s:S,partial:partial||late(),scoped:scoped};
rep.sig=JSON.stringify([rep.n,S]);
if(pick<0)return rep;
return rep.sig===sig&&pick<C.length?C[pick]:null}`
