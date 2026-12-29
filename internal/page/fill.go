package page

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	cdproto "github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/dom"
	"github.com/chromedp/cdproto/page"
	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/snapshot"
)

// FillOptions are the parameters of Fill.
type FillOptions struct {
	Common
	Locator
	// Text replaces the field's text (or is added to it with Append).
	Text string
	// Append keeps the current text and adds Text at the end.
	Append bool
	// Slowly types one key at a time, for fields that react to each key.
	Slowly bool
	// Submit presses Enter after typing.
	Submit bool
	// Force skips the stability and hit tests.
	Force bool
}

// SelectOptions are the parameters of Select.
type SelectOptions struct {
	Common
	Locator
	// Values are option values or labels; several only for a multiple select.
	Values []string
}

// CheckOptions are the parameters of Check.
type CheckOptions struct {
	Common
	Locator
	// Checked is the wanted state (default true).
	Checked *bool
	Force   bool
}

// field is what jsField reports.
type field struct {
	Kind      string `json:"kind"`
	Tag       string `json:"tag"`
	Type      string `json:"type"`
	Role      string `json:"role"`
	Readonly  bool   `json:"readonly"`
	Multiple  bool   `json:"multiple"`
	MaxLength int    `json:"maxlength"`
	OTP       bool   `json:"otp"`
	// Restricted: the field has a pattern or an input mode.
	Restricted bool `json:"restricted"`
}

func (f field) textual() bool {
	switch f.Kind {
	case "text", "textarea", "contenteditable", "ariatext":
		return true
	}
	return false
}

type focusState struct {
	Inside   bool   `json:"inside"`
	Editable bool   `json:"editable"`
	Desc     string `json:"desc"`
	// Name is the focused element's name as the page gave it; focusState masks it whole and
	// puts it, shortened, into Desc.
	Name string `json:"name"`
	Self bool   `json:"self"`
}

// Fill types text into a text field, replacing what it holds, and checks
// that the field shows it. A native select takes the text as an option, a
// checkbox takes true or false.
func (p *Page) Fill(ctx context.Context, o FillOptions) *action.Result {
	return p.job(ctx, "fill", o.Common, func(ctx context.Context, r *action.Result) error {
		sp, err := o.spec()
		if err != nil {
			return err
		}
		timeout := o.timeout(defaultActionTimeout)
		h, err := p.resolveWait(ctx, sp, timeout)
		if err != nil {
			return err
		}
		p.noteHandle(ctx, r, h)
		var f field
		if err := p.callOn(ctx, h.sess, h.obj, jsField, nil, &f); err != nil {
			return err
		}
		reportPassword(ctx, f, o.Text)
		switch f.Kind {
		case "checkbox", "radio", "ariacheck", "ariaradio":
			want, ok := parseBool(o.Text)
			if !ok {
				return action.InvalidArgs("fill", "text", "must be true or false for "+h.desc(), "true or false, or use check")
			}
			return p.setChecked(ctx, r, h, f, want, o.Common, o.Force)
		case "file":
			return action.New(action.CodeNotEditable, h.desc()+" is a file input; it takes files, not text. Nothing was typed.",
				"Upload a file to it instead of filling it.")
		case "custom-select":
			return action.NotASelect(h.desc(), h.label(), f.Role)
		}
		sp = spec{raw: h.label(), kind: kindRef, ref: h.ref, nth: -1}
		if f.Kind == "select" || f.Kind == "direct" {
			rd, err := p.actionableControl(ctx, h, actOpts{timeout: timeout, enabled: true})
			if err != nil {
				return err
			}
			if f.Kind == "select" {
				return p.selectOptions(ctx, r, rd.h, f, []string{o.Text}, time.Now().Add(timeout+p.selectBudget(ctx)))
			}
			if f.Readonly {
				return readOnly(rd.h)
			}
			return p.fillDirect(ctx, r, rd.h, f, o.Text)
		}
		if err := p.reveal(ctx, r, h, actOpts{timeout: timeout, hit: true, enabled: true, force: o.Force}); err != nil {
			return err
		}
		rd, err := p.actionable(ctx, sp, actOpts{timeout: timeout, hit: true, enabled: true, force: o.Force})
		if err != nil {
			return err
		}
		h = rd.h
		if f.Readonly {
			return readOnly(h)
		}
		return p.typeInto(ctx, r, rd, f, o)
	})
}

// readOnly refuses to fill a field the browser lets nobody type in.
func readOnly(h *handle) error {
	return action.New(action.CodeNotEditable, h.desc()+" is read-only. Nothing was typed.",
		"It may be filled by another control, such as a date picker; look for one next to it.")
}

func parseBool(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "on", "yes", "1", "checked":
		return true, true
	case "false", "off", "no", "0", "unchecked":
		return false, true
	}
	return false, false
}

func directFormat(t string) string {
	switch t {
	case "date":
		return "Use the format YYYY-MM-DD."
	case "datetime-local":
		return "Use the format YYYY-MM-DDTHH:MM."
	case "month":
		return "Use the format YYYY-MM."
	case "week":
		return "Use the format YYYY-Www, such as 2026-W05."
	case "time":
		return "Use the format HH:MM (24-hour)."
	case "color":
		return "Use a lowercase hex color such as #3366ff."
	case "range":
		return "Use a number within the slider's range and step."
	}
	return "Check the field's format."
}

// typeInto focuses a text field (or the text field inside a wrapper),
// clears it, types the text and verifies it.
func (p *Page) typeInto(ctx context.Context, r *action.Result, rd *ready, f field, o FillOptions) error {
	h := rd.h
	// wasUnder: the tab was under the secret rules (fieldlock.go) before this fill, so its
	// editors and fields may hold a secret already.
	wasUnder := p.UnderSecretRules(ctx)
	// A field that holds a typed secret is only replaced whole: adding to
	// it is refused (see fieldlock.go).
	wasLocked := p.secretField(h.key)
	if o.Append && wasLocked {
		return fieldLocked("the field holds a secret typed by the tool, and appending would change part of it")
	}
	segs := []Segment{{Text: o.Text}}
	origins, chainOK := p.origins(ctx, h)
	var pin *secretPin
	fc := FieldContext{Ref: h.label(), Role: h.role, Name: h.name, InputType: f.Type, Origins: origins, Tool: "fill"}
	if p.o.TextTransform != nil {
		// The field's document as it is when the origins are taken: a
		// secret may only go to this document.
		pin, _ = p.pinSecret(ctx, h, origins)
		var err error
		if segs, err = p.o.TextTransform(ctx, fc, o.Text); err != nil {
			return err
		}
	}
	secret := false
	for _, s := range segs {
		secret = secret || s.Secret
	}
	if !secret {
		pin = nil
	}
	// The boxes a secret was typed across hold one value: one box is not
	// replaced on its own, and a secret goes in again only from the first.
	if g := p.codeGroup(h.key); g != nil {
		if !secret {
			return fieldLocked("the field is one of a row of code boxes a secret was typed across, and filling one box would change part of the code")
		}
		if g[0] != h.key {
			return fieldLocked("the field is one of a row of code boxes a secret was typed across; a code goes into the row again only from its first box")
		}
	}
	if secret {
		if !chainOK {
			return action.SecretRefused("the frame the field is in could not be traced to the page")
		}
		if pin == nil {
			return secretTargetChanged("the field's document could not be read")
		}
		for _, s := range segs {
			if s.Secret {
				p.rememberSecret(s.Text, s.Name, s.Kind)
			}
		}
		p.mu.Lock()
		p.secrets[h.key] = true
		p.mu.Unlock()
		if err := p.markSecretDoc(ctx, h.sess, h.key); err != nil {
			return err
		}
		if err := p.noteSecretField(ctx, h); err != nil {
			return err
		}
		if p.o.SecretArmed != nil {
			if err := p.o.SecretArmed(ctx, fc); err != nil {
				return err
			}
		}
	}
	// Focus with a trusted click, as a person would; then make sure the
	// focus is in a text field that is (or is inside) the element.
	if rd.quad != (input.Quad{}) {
		if o.Append {
			// The click must not step a locked number field this fill would then add to; a fill
			// that replaces the value replaces whatever the click left.
			if err := p.pressLock(ctx, rd.point); err != nil {
				return err
			}
		}
		if err := p.drv.Click(ctx, p.s, input.Target{Quad: rd.quad, Point: rd.point}, input.ClickOpts{Button: input.Left, Count: 1}); err != nil {
			return err
		}
	}
	wrapper := false
	fs, err := p.focusState(ctx, h)
	if err != nil {
		return err
	}
	if !fs.Inside || !fs.Editable {
		if f.textual() {
			_, _ = cdproto.Call(ctx, h.sess, dom.Focus, dom.FocusParams{BackendNodeID: cdproto.BackendNodeID(h.key.Backend)})
		} else {
			var ok bool
			_ = p.callOn(ctx, h.sess, h.obj, jsFocusEditableIn, nil, &ok)
		}
		if fs, err = p.focusState(ctx, h); err != nil {
			return err
		}
		if !fs.Inside || !fs.Editable {
			return action.NotEditable(h.desc(), fs.Desc)
		}
	}
	wrapper = !fs.Self
	read := func() (string, error) { return p.fieldValue(ctx, h, wrapper) }
	// own is the element that takes the text: the field, or the one
	// focused inside a wrapper. It is locked along with the field when a
	// secret goes in, and every character is checked to go there or to an
	// unlocked field.
	own, ownSess, ownObj := h.key, h.sess, h.obj
	// under: the tab is under the secret rules (fieldlock.go), so what its fields hold is not
	// repeated in a message unless it is the text this fill sent.
	under := p.UnderSecretRules(ctx)
	offstage := false
	if under {
		if fn, err := p.focusedField(ctx); err == nil && fn != nil {
			own, ownSess, ownObj, offstage = fn.key, fn.sess, fn.obj, fn.offstage
		}
	}
	if o.Append {
		if own != h.key && p.secretField(own) {
			return fieldLocked("the field holds a secret typed by the tool, and appending would change part of it")
		}
		// Appending is an edit: under the secret rules only of text the tool knows, a secret
		// that is appended included.
		if !secret || wasUnder {
			if err := p.fieldLock(ctx, nil, lockText); err != nil {
				return err
			}
		}
	}
	if wasUnder {
		// A fill replaces the whole value of the field it goes to. The hidden input of an
		// editor holds none of the editor's text, so a fill there would put text inside it.
		var li lockInfo
		if err := p.callOn(ctx, ownSess, ownObj, jsLockInfo, nil, &li); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fieldLocked("the field could not be read" + lockWhere)
		}
		// An input declared for a one-time code, kept out of sight by the widget that draws the
		// digits, holds the code as its own value: a secret that replaces it goes in.
		codeInput := secret && !o.Append && !offstage && li.Code && own == h.key
		if (li.Opaque || offstage) && !codeInput {
			return keysLocked("the field takes keys for an editor or a widget that keeps its text elsewhere (it has an edit context, or it is " +
				"smaller than a field a person types into)" + lockWhere + ", so a fill could not replace what it holds")
		}
	}
	if secret && own != h.key {
		p.mu.Lock()
		p.secrets[own] = true
		p.mu.Unlock()
	}
	guard := p.lockGuard(ctx, own, ownSess, ownObj)
	// A whole replacement with plain text leaves no typed secret in the
	// field, and what the field then holds is the tool's own text when the
	// text sent accounts for it (typingLock.done): not when the page put
	// anything else there, inside this fill's own input included.
	settle := func() {
		if secret {
			return
		}
		if !o.Append {
			p.unmarkField(h.key, own)
		}
		guard.done(ctx)
	}

	prefix := ""
	if o.Append {
		if prefix, err = read(); err != nil {
			return err
		}
		if err := p.caretToEnd(ctx, f); err != nil {
			return err
		}
	} else if err := p.clearField(ctx, r, h, wrapper, read, under); err != nil {
		return err
	} else {
		guard.before, guard.known = "", true // emptied: what it holds from here on is this fill's
	}
	// Anything that held or will hold a secret is never echoed and is
	// verified without reading the value back.
	sensitive := secret || f.Type == "password" || p.secretField(h.key) || p.hasSecret(prefix)

	perKey := o.Slowly || f.MaxLength == 1 || f.OTP
	// Passwords and one-time codes are typed like secrets: key by key,
	// never mistyped. Other text is typed with the driver's rhythm unless
	// input is off, where it is inserted (key by key only for fields that
	// act on each key); careful mode may slip a corrected typo into free
	// prose.
	sensitiveField := f.Type == "password" || f.OTP
	mode := p.inputMode(ctx)
	// No typos while a field may hold a secret: their Backspace is an edit.
	typos := mode == input.ModeCareful && !perKey && f.freeText() && !under
	nl := "space"
	switch f.Kind {
	case "textarea":
		nl = "enter"
	case "contenteditable", "ariatext":
		nl = "shift-enter"
	}
	total := 0
	for _, s := range segs {
		total += utf8.RuneCountInString(sensitiveValue(f, s.Text))
	}
	pin.setTotal(total)
	expect := prefix
	dropped := 0 // line breaks a single-line field could not take
	defer func() {
		if dropped > 0 {
			r.AddNotice("line_breaks_dropped", fmt.Sprintf("%d line break(s) in the text were left out: %s holds a single line", dropped, h.desc()), nil)
		}
	}()
	for _, s := range segs {
		if s.Secret || sensitiveField {
			// Typed whole, one character at a time and re-checked before
			// each; a line break in it is inserted as text, never pressed.
			if err := pin.check(ctx, p); err != nil {
				return err
			}
			if !s.Secret {
				guard.sends(sensitiveValue(f, s.Text))
			}
			n, err := p.typeSensitive(ctx, f, s.Text, pin, s.Secret, s.Kind, guard.check)
			dropped += n
			if err != nil {
				return err
			}
			expect += sensitiveValue(f, s.Text)
			continue
		}
		parts := strings.Split(s.Text, "\n")
		for i, part := range parts {
			// Before every piece of a value that holds a secret: is the
			// focus still on the field, in the authorised document?
			if err := pin.check(ctx, p); err != nil {
				return err
			}
			if err := guard.check(ctx); err != nil {
				return err
			}
			if i > 0 {
				switch nl {
				case "enter":
					guard.sends("\n")
					if err := p.pressKey(ctx, "Enter"); err != nil {
						return err
					}
					expect += "\n"
				case "shift-enter":
					guard.sends("\n")
					if err := p.pressKey(ctx, "Shift+Enter"); err != nil {
						return err
					}
					expect += "\n"
				default:
					part = " " + part
				}
			}
			if part == "" {
				continue
			}
			guard.sends(part)
			switch {
			case perKey || mode != input.ModeOff:
				err = p.typeChecked(withInput(ctx, func(co *input.CallOptions) { co.Typos = typos }), part, guard.check)
			default:
				err = p.drv.InsertText(ctx, p.s, part)
			}
			if err != nil {
				return err
			}
			expect += part
		}
	}

	if pin.split() {
		// A one-time-code widget moved the focus on box by box: the boxes
		// hold the value between them.
		ok, err := pin.holds(ctx, p, expect)
		if err != nil {
			return err
		}
		if !ok {
			return action.TypeVerifyFailed(h.desc(), snapshot.MaskedValue, f.MaxLength)
		}
		p.noteCodeGroup(pin)
		r.AddNotice("value_split", fmt.Sprintf("the secret was typed across %d code boxes starting at %s", len(pin.boxes)+1, h.desc()), nil)
		r.Set("value", snapshot.MaskedValue)
		if o.Submit {
			return p.pressKey(ctx, "Enter")
		}
		return nil
	}
	if sensitive {
		ok, err := p.waitValueIs(ctx, h, wrapper, expect)
		if err != nil {
			return err
		}
		if !ok {
			return action.TypeVerifyFailed(h.desc(), snapshot.MaskedValue, f.MaxLength)
		}
		settle()
		r.Set("value", snapshot.MaskedValue)
		if o.Submit {
			return p.pressKey(ctx, "Enter")
		}
		return nil
	}
	got, err := p.waitValue(ctx, read, expect)
	if err != nil {
		return err
	}
	shown := got
	switch {
	case p.hasSecret(got), under && !ownText(got, expect):
		// Under the secret rules a field's text is repeated only when it is this fill's own:
		// anything else may be a secret the page put there, in a form no masking knows.
		shown = snapshot.MaskedValue
	default:
		shown = p.Mask(got) // masked whole before a message shortens it
	}
	switch {
	case got == expect || (f.Kind != "text" && foldSpace(got) == foldSpace(expect)):
	case perKey && (f.MaxLength == 1 || f.OTP) && got != "" && strings.HasPrefix(expect, got):
		r.AddNotice("value_split", fmt.Sprintf("the text was typed across several fields starting at %s", h.desc()), nil)
	case f.MaxLength > 0 && len([]rune(got)) == f.MaxLength && strings.HasPrefix(expect, got):
		return action.TypeVerifyFailed(h.desc(), shown, f.MaxLength)
	case got != "" && alnum(got) == alnum(expect):
		if shown == snapshot.MaskedValue {
			r.AddNotice("value_reformatted", "the page reformatted the text; what the field shows now is not repeated here", nil)
		} else {
			r.AddNotice("value_reformatted", fmt.Sprintf("the page reformatted the text to %q", p.clip(shown, 60)), map[string]any{"value": shown})
		}
	default:
		return action.TypeVerifyFailed(h.desc(), shown, 0)
	}
	settle()
	r.Set("value", shown)
	if o.Submit {
		return p.pressKey(ctx, "Enter")
	}
	return nil
}

// waitValueIs checks, in the page's isolated world and without reading the
// value back, that the field shows expect; it retries for up to 500 ms.
func (p *Page) waitValueIs(ctx context.Context, h *handle, wrapper bool, expect string) (bool, error) {
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		var ok bool
		var err error
		if wrapper {
			err = p.o.Worlds.CallValue(ctx, h.sess, cdproto.FrameID(h.key.FrameID), jsFocusedValueIs, []any{expect}, &ok)
		} else {
			err = p.callOn(ctx, h.sess, h.obj, jsValueIs, []any{expect}, &ok)
		}
		if err != nil || ok || time.Now().After(deadline) {
			return ok, err
		}
		if !sleep(ctx, 25*time.Millisecond) {
			return false, nil
		}
	}
}

// waitValue reads the field until it shows expect (pages update fields on
// input events, sometimes a frame later), for up to 500 ms; it returns the
// last value read.
func (p *Page) waitValue(ctx context.Context, read func() (string, error), expect string) (string, error) {
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		got, err := read()
		if err != nil || got == expect || time.Now().After(deadline) {
			return got, err
		}
		if !sleep(ctx, 25*time.Millisecond) {
			return got, nil
		}
	}
}

func foldSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// ownText reports whether got, text read back from a field, is the text the tool sent to it
// (expect): all of it, the start of it a length limit kept, or the same letters and digits in
// another case or with other characters between them (a page that reformats what is typed).
// Only such text is repeated in a message in a tab under the secret rules.
func ownText(got, expect string) bool {
	return got == expect || strings.HasPrefix(expect, got) || alnum(got) == alnum(expect)
}

func alnum(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

func (p *Page) focusState(ctx context.Context, h *handle) (focusState, error) {
	var fs focusState
	err := p.callOn(ctx, h.sess, h.obj, jsFocusState, nil, &fs)
	if fs.Name != "" {
		// Masked while it is whole: a value cut in two is recognised by no rule.
		fs.Desc += ` "` + clip(p.Mask(fs.Name), 40) + `"`
		fs.Name = ""
	}
	return fs, err
}

// fieldValue reads the text of the field: the element's own, or the
// focused field's when the element is a wrapper.
func (p *Page) fieldValue(ctx context.Context, h *handle, wrapper bool) (string, error) {
	var v string
	if wrapper {
		err := p.o.Worlds.CallValue(ctx, h.sess, cdproto.FrameID(h.key.FrameID), jsFocusedValue, nil, &v)
		return v, err
	}
	err := p.callOn(ctx, h.sess, h.obj, jsValue, nil, &v)
	return v, err
}

// clearField empties a field with select-all and Backspace, as a person
// would, then through the native value setter (with an untrusted_events
// notice); CLEAR_FAILED otherwise.
func (p *Page) clearField(ctx context.Context, r *action.Result, h *handle, wrapper bool, read func() (string, error), under bool) error {
	v, err := read()
	if err != nil || v == "" {
		return err
	}
	if err := p.pressKey(ctx, "ControlOrMeta+A"); err != nil {
		return err
	}
	if err := p.pressKey(ctx, "Backspace"); err != nil {
		return err
	}
	if v, err = read(); err != nil || v == "" {
		return err
	}
	if !wrapper {
		var got string
		if err := p.callOn(ctx, h.sess, h.obj, jsSetValue, []any{""}, &got); err != nil {
			return err
		}
		untrusted(r, h.desc()+" did not clear with select-all and Backspace; it was emptied by script")
		if v, err = read(); err != nil || v == "" {
			return err
		}
	}
	if under || p.secretField(h.key) || p.hasSecret(v) {
		return action.ClearFailedSecret(h.desc()) // not even how much is left
	}
	return action.ClearFailed(h.desc(), len([]rune(v)))
}

// caretToEnd moves the caret to the end of the focused field.
func (p *Page) caretToEnd(ctx context.Context, f field) error {
	mac := p.o.Platform.Mac()
	switch {
	case f.Kind == "text" && mac:
		return p.pressKey(ctx, "Meta+ArrowRight")
	case f.Kind == "text":
		return p.pressKey(ctx, "End")
	case mac:
		return p.pressKey(ctx, "Meta+ArrowDown")
	}
	return p.pressKey(ctx, "Control+End")
}

func (p *Page) pressKey(ctx context.Context, chord string) error {
	c, err := input.ParseChord(chord, p.o.Platform)
	if err != nil {
		return err
	}
	return p.drv.Key(ctx, p.s, c, input.KeyPress)
}

// origins lists the origins of the frame chain of a field, innermost
// first, ending with the top-level page. ok is false when the chain could
// not be traced (a frame missing from its tree, or a cross-site frame whose
// owner frame is unknown); callers refuse secrets then.
func (p *Page) origins(ctx context.Context, h *handle) (out []string, ok bool) {
	add := func(u string) {
		if pu, err := url.Parse(u); err == nil && pu.Host != "" {
			o := pu.Scheme + "://" + pu.Host
			if len(out) == 0 || out[len(out)-1] != o {
				out = append(out, o)
			}
		}
	}
	frame := h.key.FrameID
	if frame == "" {
		frame = string(h.sess.TargetID())
	}
	s := h.sess
	for depth := 0; depth < 32; depth++ {
		ft, err := cdproto.Call(ctx, s, page.GetFrameTree, cdproto.Empty{})
		if err != nil {
			return out, false
		}
		chain := frameChain(ft.FrameTree, frame)
		if chain == nil {
			return out, false
		}
		for i := len(chain) - 1; i >= 0; i-- {
			add(chain[i])
		}
		if s.ID() == p.s.ID() {
			return out, true
		}
		// A cross-site frame: continue in the frame that holds its owner
		// element, which may itself be a same-site child frame of the parent.
		par := s.Parent()
		if par == nil || p.o.Manager == nil {
			return out, false
		}
		info, found := p.o.Manager.Get(s.TargetID())
		if !found || info.ParentFrameID == "" {
			return out, false
		}
		frame, s = string(info.ParentFrameID), par
	}
	return out, false
}

// frameChain returns the URLs from the root frame down to frame.
func frameChain(t *page.FrameTree, frame string) []string {
	if t == nil || t.Frame == nil {
		return nil
	}
	if string(t.Frame.ID) == frame {
		return []string{t.Frame.URL}
	}
	for _, c := range t.ChildFrames {
		if sub := frameChain(c, frame); sub != nil {
			return append([]string{t.Frame.URL}, sub...)
		}
	}
	return nil
}

// Select picks options of a native <select> by value or label.
func (p *Page) Select(ctx context.Context, o SelectOptions) *action.Result {
	return p.job(ctx, "select", o.Common, func(ctx context.Context, r *action.Result) error {
		sp, err := o.spec()
		if err != nil {
			return err
		}
		if len(o.Values) == 0 {
			return action.InvalidArgs("select", "values", "is empty", `one option value or label, such as ["Canada"]`)
		}
		first, err := p.resolveWait(ctx, sp, o.timeout(defaultActionTimeout))
		if err != nil {
			return err
		}
		rd, err := p.actionableControl(ctx, first, actOpts{timeout: o.timeout(defaultActionTimeout), enabled: true})
		if err != nil {
			return err
		}
		rd.h.rebound = rd.h.rebound || first.rebound
		p.noteHandle(ctx, r, rd.h)
		var f field
		if err := p.callOn(ctx, rd.h.sess, rd.h.obj, jsField, nil, &f); err != nil {
			return err
		}
		if f.Kind != "select" {
			return action.NotASelect(rd.h.desc(), rd.h.label(), rd.h.role)
		}
		return p.selectOptions(ctx, r, rd.h, f, o.Values, time.Now().Add(o.timeout(defaultActionTimeout)+p.selectBudget(ctx)))
	})
}

// Check sets a checkbox, radio or switch to the wanted state by clicking
// it (or its label when the input itself is hidden).
func (p *Page) Check(ctx context.Context, o CheckOptions) *action.Result {
	want := true
	if o.Checked != nil {
		want = *o.Checked
	}
	tool := "check"
	if !want {
		tool = "uncheck"
	}
	return p.job(ctx, tool, o.Common, func(ctx context.Context, r *action.Result) error {
		sp, err := o.spec()
		if err != nil {
			return err
		}
		h, err := p.resolveWait(ctx, sp, o.timeout(defaultActionTimeout))
		if err != nil {
			return err
		}
		p.noteHandle(ctx, r, h)
		var f field
		if err := p.callOn(ctx, h.sess, h.obj, jsField, nil, &f); err != nil {
			return err
		}
		switch f.Kind {
		case "checkbox", "radio", "ariacheck", "ariaradio":
		default:
			var st string
			if err := p.callOn(ctx, h.sess, h.obj, jsChecked, nil, &st); err != nil {
				return err
			}
			if st == "" {
				return action.New(action.CodeNotCheckable, h.desc()+" is not a checkbox, radio or switch",
					"Click it instead, or check the control it labels.")
			}
		}
		return p.setChecked(ctx, r, h, f, want, o.Common, o.Force)
	})
}

// setChecked clicks h (or its label) until it has the wanted state.
func (p *Page) setChecked(ctx context.Context, r *action.Result, h *handle, f field, want bool, c Common, force bool) error {
	state := func() (string, error) {
		var st string
		err := p.callOn(ctx, h.sess, h.obj, jsChecked, nil, &st)
		return st, err
	}
	st, err := state()
	if err != nil {
		return err
	}
	if st == fmt.Sprint(want) {
		r.AddNotice("check_noop", fmt.Sprintf("%s was already %s", h.desc(), checkWord(want)), nil)
		r.Set("checked", want)
		return nil
	}
	if !want && (f.Kind == "radio" || f.Kind == "ariaradio") {
		return action.NotCheckable(h.desc())
	}
	timeout := c.timeout(defaultActionTimeout)
	sp := spec{raw: h.label(), kind: kindRef, ref: h.ref, nth: -1}
	// Custom checkboxes hide the input and draw something in its place: go
	// there without waiting for the input to show.
	opts := actOpts{timeout: timeout, hit: true, enabled: true, force: force}
	var at *handle
	if p.hiddenControl(ctx, h) {
		s, direct := p.standIn(ctx, h)
		if s == nil && !direct {
			return action.NotVisible(h.desc(), "hidden")
		}
		at = s
	}
	labelRef := ""
	if at != nil {
		labelRef, sp = at.label(), refSpec(at)
	}
	rd, err := p.actionable(ctx, sp, opts)
	if err != nil {
		return err
	}
	if err := p.drv.Click(ctx, p.s, input.Target{Quad: rd.quad, Point: rd.point}, input.ClickOpts{Button: input.Left, Count: 1}); err != nil {
		return err
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		if st, err = state(); err != nil {
			return err
		}
		if st == fmt.Sprint(want) {
			r.Set("checked", want)
			return nil
		}
		if time.Now().After(deadline) || !sleep(ctx, 25*time.Millisecond) {
			break
		}
	}
	if labelRef == "" {
		if lh, _ := p.labelOf(ctx, h); lh != nil {
			labelRef = lh.label()
		}
	}
	return action.CheckFailed(h.desc(), checkWord(st == "true"), labelRef)
}

func checkWord(b bool) string {
	if b {
		return "checked"
	}
	return "unchecked"
}

// labelOf returns the label element of a form control, with a ref.
func (p *Page) labelOf(ctx context.Context, h *handle) (*handle, error) {
	res, err := p.callOnRaw(ctx, h.sess, h.obj, jsLabelOf, nil, false)
	if err != nil || res == nil || res.ObjectID == "" {
		return nil, err
	}
	lh, err := p.handleForObject(ctx, h.sess, h.key.FrameID, res.ObjectID)
	if err != nil {
		return nil, err
	}
	if lh.role == "" || lh.role == "LabelText" || lh.role == "generic" {
		lh.role = "label"
	}
	return lh, nil
}

// resolveWait resolves a target, waiting up to timeout for a selector to
// match something.
func (p *Page) resolveWait(ctx context.Context, sp spec, timeout time.Duration) (*handle, error) {
	deadline := time.Now().Add(timeout)
	for {
		h, err := p.resolve(ctx, sp)
		if err == nil || action.CodeOf(err) != action.CodeElementNotFound || sp.kind == kindRef || time.Now().After(deadline) {
			return h, err
		}
		if !sleep(ctx, pollEvery) {
			return nil, err
		}
	}
}
