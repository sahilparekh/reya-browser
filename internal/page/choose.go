package page

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cdp"
	"github.com/sahilparekh/reya-browser/internal/input"
)

// Native selects and date/time inputs are driven with trusted input, as a
// person would: type-ahead and arrow keys on a focused select, clicks with
// the platform's toggle modifier on a multiple select, digits typed into
// each segment of a date or time input. When that does not produce the
// wanted value, the value is set by script as a last resort and the result
// carries an untrusted_events notice: the page then saw input and change
// events it can tell were not a person's.

// selectPlan is what a select needs to change.
type selectPlan struct {
	Selected []string `json:"selected"`
	Indices  []int    `json:"indices"`
	Changed  bool     `json:"changed"`
	Missing  *string  `json:"missing"`
	Multi    bool     `json:"multi"`
	Multiple bool     `json:"multiple"`
	Options  []string `json:"options"`
	Prefix   string   `json:"prefix"`
}

// selectOptions sets a native select's options with trusted input, retrying
// until deadline, and falls back to setting them by script.
func (p *Page) selectOptions(ctx context.Context, r *action.Result, h *handle, f field, values []string, deadline time.Time) error {
	var plan selectPlan
	if err := p.callOn(ctx, h.sess, h.obj, jsSelectPlan, []any{values}, &plan); err != nil {
		return err
	}
	if plan.Missing != nil {
		return action.OptionNotFound(*plan.Missing, h.desc(), plan.Options)
	}
	if plan.Multi {
		return action.InvalidArgs("select", "values", h.desc()+" takes one option", "a single value")
	}
	r.Set("selected", plan.Selected)
	if !plan.Changed {
		r.AddNotice("select_noop", fmt.Sprintf("%s already had %s selected", h.desc(), strings.Join(plan.Selected, ", ")), nil)
		return nil
	}
	var ok bool
	var err error
	if plan.Multiple {
		ok, err = p.selectByClicks(ctx, h, plan.Indices)
	} else {
		label := plan.Prefix
		if label == "" {
			label = plan.Selected[0]
		}
		ok, err = p.selectByKeys(ctx, h, plan.Indices[0], label, deadline)
	}
	if err != nil || ok {
		return err
	}
	var res struct {
		Selected []string `json:"selected"`
	}
	if err := p.callOn(ctx, h.sess, h.obj, jsSelect, []any{values}, &res); err != nil {
		return err
	}
	untrusted(r, h.desc()+" did not take the choice from the keyboard or pointer; the options were set by script")
	return nil
}

// untrusted adds the notice for a scripted fallback.
func untrusted(r *action.Result, why string) {
	r.AddNotice("untrusted_events", why+", so the page saw input and change events it can tell were not a person's", nil)
}

// selectedIndices reads the selected option indices of a select.
func (p *Page) selectedIndices(ctx context.Context, h *handle) ([]int, error) {
	var idx []int
	err := p.callOn(ctx, h.sess, h.obj, jsSelectedIndices, nil, &idx)
	return idx, err
}

// typeAheadReset is how long the browser keeps a type-ahead search going
// between keys (one second), with a margin.
const typeAheadReset = 1100 * time.Millisecond

// selectByKeys focuses a single select and chooses an option with the
// keyboard, as a person would, and reports whether it ended up selected:
//
//  1. type the shortest start of the option's label that no other option
//     shares (type-ahead matches a prefix; fewer keys, less time);
//  2. when that missed (on a busy machine the keys of one word can arrive
//     more than a second apart, which restarts the search), press the
//     label's first character again and again: each press moves to the
//     next option starting with it, whatever the timing;
//  3. where arrow keys do not open the popup, walk with them.
//
// Every step is verified, and it gives up at deadline.
func (p *Page) selectByKeys(ctx context.Context, h *handle, want int, label string, deadline time.Time) (bool, error) {
	ctx = p.atMostFast(ctx)
	if _, err := cdproto.Call(ctx, h.sess, dom.Focus, dom.FocusParams{BackendNodeID: cdproto.BackendNodeID(h.key.Backend)}); err != nil {
		return false, nil
	}
	is := func() (bool, int, error) {
		idx, err := p.selectedIndices(ctx, h)
		if err != nil || len(idx) == 0 {
			return false, -1, err
		}
		return idx[0] == want, idx[0], nil
	}
	// Every key is checked to go to the select (fieldlock.go): the page may
	// move the focus.
	guard := p.lockGuard(ctx, h.key, h.sess, h.obj)
	// A leading space would open the popup instead.
	label = strings.TrimSpace(label)
	if label != "" {
		if err := p.typeChecked(ctx, label, guard.check); err != nil {
			return false, err
		}
		if ok, _, err := is(); ok || err != nil {
			return ok, err
		}
		first := []rune(label)[0]
		if _, _, typeable := input.CharKey(first); typeable && time.Now().Add(typeAheadReset).Before(deadline) {
			if !sleep(ctx, typeAheadReset) { // start a fresh search
				return false, ctx.Err()
			}
			_, start, err := is()
			if err != nil {
				return false, err
			}
			seen := map[int]bool{start: true}
			for time.Now().Before(deadline) {
				if err := p.typeChecked(ctx, string(first), guard.check); err != nil {
					return false, err
				}
				ok, now, err := is()
				if ok || err != nil {
					return ok, err
				}
				if seen[now] {
					break // went round every option starting with it
				}
				seen[now] = true
			}
		}
	}
	if runtime.GOOS == "darwin" {
		return false, nil // arrow keys open the popup on macOS
	}
	_, cur, err := is()
	if err != nil {
		return false, err
	}
	for time.Now().Before(deadline) {
		key := "ArrowDown"
		if cur > want {
			key = "ArrowUp"
		}
		if err := guard.check(ctx); err != nil {
			return false, err
		}
		if err := p.pressKey(ctx, key); err != nil {
			return false, err
		}
		ok, now, err := is()
		if ok || err != nil {
			return ok, err
		}
		if now == cur {
			return false, nil // stuck at a disabled option or an edge
		}
		cur = now
	}
	return false, nil
}

// selectByClicks chooses options of a multiple select with clicks: the
// first one alone, the rest with the platform's toggle modifier.
func (p *Page) selectByClicks(ctx context.Context, h *handle, want []int) (bool, error) {
	mod := input.ModCtrl
	if p.o.Platform.Mac() {
		mod = input.ModMeta
	}
	chain, err := p.frameChain(ctx, h.sess, true)
	if err != nil {
		return false, nil
	}
	for i, idx := range want {
		obj, err := p.callOnRaw(ctx, h.sess, h.obj, jsOptionAt, []any{idx}, false)
		if err != nil || obj == nil || obj.ObjectID == "" {
			return false, err
		}
		q, ok, err := p.optionQuad(ctx, h.sess, obj.ObjectID, chain)
		if err != nil || !ok {
			return false, err
		}
		o := input.ClickOpts{Button: input.Left, Count: 1}
		if i > 0 {
			o.Mods = mod
		}
		if err := p.drv.Click(ctx, p.s, input.Target{Quad: q, Point: q.Center()}, o); err != nil {
			return false, err
		}
	}
	got, err := p.selectedIndices(ctx, h)
	if err != nil {
		return false, err
	}
	return sameInts(got, want), nil
}

// optionQuad scrolls an option into view inside its list box and returns
// its box in top-level viewport coordinates.
func (p *Page) optionQuad(ctx context.Context, s *cdp.Session, obj cdpruntime.RemoteObjectID, chain []frameMap) (input.Quad, bool, error) {
	_, _ = cdproto.Call(ctx, s, dom.ScrollIntoViewIfNeeded, dom.ScrollIntoViewIfNeededParams{ObjectID: obj})
	res, err := cdproto.Call(ctx, s, dom.GetContentQuads, dom.GetContentQuadsParams{ObjectID: obj})
	if err != nil || len(res.Quads) == 0 || len(res.Quads[0]) < 8 {
		return input.Quad{}, false, nil
	}
	var q input.Quad
	copy(q[:], res.Quads[0])
	for i := 0; i < 4; i++ {
		pt := mapOut(chain, input.Point{X: q[2*i], Y: q[2*i+1]})
		q[2*i], q[2*i+1] = pt.X, pt.Y
	}
	return q, q.Area() >= 4, nil
}

func sameInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[int]bool{}
	for _, x := range a {
		seen[x] = true
	}
	for _, x := range b {
		if !seen[x] {
			return false
		}
	}
	return true
}

// fillDirect fills inputs that have no free-text typing model. Date and
// time inputs are typed segment by segment; color and range, and any input
// the keys did not fill, are set through the native setter.
func (p *Page) fillDirect(ctx context.Context, r *action.Result, h *handle, f field, text string) error {
	switch f.Type {
	case "date", "time", "datetime-local", "month", "week":
		parts, ok := dateParts(f.Type, text)
		if !ok {
			return action.New(action.CodeTypeVerifyFailed, fmt.Sprintf("%s does not take %q", h.desc(), p.clip(text, 40)),
				directFormat(f.Type))
		}
		done, err := p.typeDate(ctx, h, parts, text)
		if err != nil {
			return err
		}
		if done {
			r.Set("value", text)
			return nil
		}
	}
	var got string
	if err := p.callOn(ctx, h.sess, h.obj, jsSetValue, []any{text}, &got); err != nil {
		return err
	}
	if got != text {
		msg := fmt.Sprintf("%s rejected %q (it shows %q)", h.desc(), p.clip(text, 40), p.clip(got, 40))
		if p.UnderSecretRules(ctx) {
			// What a field holds is not repeated in a tab under the secret rules (fieldlock.go).
			msg = fmt.Sprintf("%s rejected %q", h.desc(), p.clip(text, 40))
		}
		return action.New(action.CodeTypeVerifyFailed, msg, directFormat(f.Type))
	}
	r.Set("value", got)
	untrusted(r, fmt.Sprintf("%s is a %s input and its value was set by script", h.desc(), f.Type))
	return nil
}

var datePseudo = regexp.MustCompile(`^-webkit-datetime-edit-(year|month|day|hour|minute|second|millisecond|ampm|week)-field$`)

// dateField is one editable segment of a date or time input.
type dateField struct {
	kind    string
	backend cdproto.BackendNodeID
}

// dateFields lists the segments of a date or time input in display order
// (the order follows the browser's locale).
func (p *Page) dateFields(ctx context.Context, h *handle) ([]dateField, error) {
	depth := int64(-1)
	pierce := true
	res, err := cdproto.Call(ctx, h.sess, dom.DescribeNode, dom.DescribeNodeParams{
		BackendNodeID: cdproto.BackendNodeID(h.key.Backend), Depth: &depth, Pierce: &pierce})
	if err != nil {
		return nil, err
	}
	var out []dateField
	var walk func(n *cdproto.Node)
	walk = func(n *cdproto.Node) {
		if n == nil {
			return
		}
		for i := 0; i+1 < len(n.Attributes); i += 2 {
			if n.Attributes[i] == "pseudo" {
				if m := datePseudo.FindStringSubmatch(n.Attributes[i+1]); m != nil {
					out = append(out, dateField{kind: m[1], backend: n.BackendNodeID})
				}
			}
		}
		for _, c := range n.ShadowRoots {
			walk(c)
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(res.Node)
	return out, nil
}

// dateParts splits a value in the input's wire format into the digits of
// each segment. An empty text clears every segment.
func dateParts(typ, text string) (map[string]string, bool) {
	if text == "" {
		return map[string]string{}, true
	}
	var date, tm string
	switch typ {
	case "date", "month", "week":
		date = text
	case "time":
		tm = text
	case "datetime-local":
		i := strings.IndexAny(text, "T ")
		if i < 0 {
			return nil, false
		}
		date, tm = text[:i], text[i+1:]
	}
	out := map[string]string{}
	num := func(s string, width, lo, hi int) (string, bool) {
		n, err := strconv.Atoi(s)
		if err != nil || n < lo || n > hi || len(s) < width {
			return "", false
		}
		return fmt.Sprintf("%0*d", width, n), true
	}
	ok := true
	set := func(k, s string, width, lo, hi int) {
		v, good := num(s, width, lo, hi)
		ok = ok && good
		out[k] = v
	}
	if date != "" {
		f := strings.Split(date, "-")
		switch typ {
		case "week":
			if len(f) != 2 || len(f[1]) != 3 || f[1][0] != 'W' {
				return nil, false
			}
			set("year", f[0], 4, 1, 275760)
			set("week", f[1][1:], 2, 1, 53)
		case "month":
			if len(f) != 2 {
				return nil, false
			}
			set("year", f[0], 4, 1, 275760)
			set("month", f[1], 2, 1, 12)
		default:
			if len(f) != 3 {
				return nil, false
			}
			set("year", f[0], 4, 1, 275760)
			set("month", f[1], 2, 1, 12)
			set("day", f[2], 2, 1, 31)
		}
	}
	if tm != "" {
		hms, ms, _ := strings.Cut(tm, ".")
		f := strings.Split(hms, ":")
		if len(f) < 2 || len(f) > 3 {
			return nil, false
		}
		set("hour", f[0], 2, 0, 23)
		set("minute", f[1], 2, 0, 59)
		if len(f) == 3 {
			set("second", f[2], 2, 0, 59)
		}
		if ms != "" {
			set("millisecond", ms, len(ms), 0, 999)
		}
	}
	return out, ok
}

// typeDate types parts into the segments of a date or time input and
// reports whether the input then holds want.
func (p *Page) typeDate(ctx context.Context, h *handle, parts map[string]string, want string) (bool, error) {
	fields, err := p.dateFields(ctx, h)
	if err != nil || len(fields) == 0 {
		return false, nil
	}
	twelve := false
	for _, fl := range fields {
		twelve = twelve || fl.kind == "ampm"
	}
	// Every key is checked to go to the input (fieldlock.go).
	guard := p.lockGuard(ctx, h.key, h.sess, h.obj)
	for _, fl := range fields {
		v, ok := parts[fl.kind]
		if want != "" && !ok {
			switch fl.kind {
			case "second":
				v = "00"
			case "millisecond":
				v = "000"
			case "ampm":
			default:
				return false, nil // a segment the value does not give
			}
		}
		if want != "" && twelve {
			hh, _ := strconv.Atoi(parts["hour"])
			switch fl.kind {
			case "hour":
				h12 := hh % 12
				if h12 == 0 {
					h12 = 12
				}
				v = fmt.Sprintf("%02d", h12)
			case "ampm":
				v = "A"
				if hh >= 12 {
					v = "P"
				}
			}
		}
		if _, err := cdproto.Call(ctx, h.sess, dom.Focus, dom.FocusParams{BackendNodeID: fl.backend}); err != nil {
			return false, nil
		}
		if want == "" {
			if err := guard.check(ctx); err != nil {
				return false, err
			}
			if err := p.pressKey(ctx, "Backspace"); err != nil {
				return false, err
			}
			continue
		}
		if err := p.typeChecked(p.atMostFast(ctx), v, guard.check); err != nil {
			return false, err
		}
	}
	got, err := p.waitValue(ctx, func() (string, error) { return p.fieldValue(ctx, h, false) }, want)
	if err != nil {
		return false, err
	}
	return got == want, nil
}
