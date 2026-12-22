package page

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// PressOptions are the parameters of Press.
type PressOptions struct {
	Common
	// Locator, if set, is focused before the keys are pressed.
	Locator
	// Keys are chords separated by spaces or commas: "Enter",
	// "Control+Shift+K", "ArrowDown ArrowDown Enter".
	Keys string
	// Repeat presses the whole sequence this many times (default 1, at most 50).
	Repeat int
}

// TypeOptions are the parameters of Type.
type TypeOptions struct {
	Common
	// Locator, if set, is focused before typing.
	Locator
	// Text is typed one key at a time into whatever has focus.
	Text string
}

// Press presses keys with trusted keyboard events, in the focused element
// (or the target, focused first).
func (p *Page) Press(ctx context.Context, o PressOptions) *action.Result {
	r := p.job(ctx, "press", o.Common, func(ctx context.Context, r *action.Result) error {
		chords, err := input.ParseKeys(o.Keys, p.o.Platform)
		if err != nil {
			return err
		}
		if len(chords) == 0 {
			return action.InvalidArgs("press", "keys", "is empty", "a key such as Enter or Control+A")
		}
		n := o.Repeat
		if n == 0 {
			n = 1
		}
		if n < 1 || n > 50 {
			return action.InvalidArgs("press", "repeat", "must be between 1 and 50", "1")
		}
		if err := p.clipboardKeys(ctx, chords); err != nil {
			return err
		}
		if strings.TrimSpace(o.Target) != "" {
			sp, err := o.spec()
			if err != nil {
				return err
			}
			h, err := p.focus(ctx, sp, o.timeout(defaultActionTimeout))
			if err != nil {
				return err
			}
			p.noteHandle(ctx, r, h)
		}
		var names []string
		for _, c := range chords {
			names = append(names, c.String())
			if c.IsSelectAll(p.o.Platform) {
				// Select-all outside a text field selects the whole page,
				// which is never what an agent means. Focus may be in a frame.
				_, fs, err := p.activeElement(ctx)
				if err != nil {
					return err
				}
				if !fs.Editable {
					return action.SelectAllRefused(fs.Desc)
				}
			}
		}
		sent := 0
		for range n {
			for _, c := range chords {
				// Checked where each key goes as it goes: a key before it may
				// have moved the focus (see fieldlock.go).
				fn, err := p.keyLock(ctx, c)
				if err != nil {
					if sent > 0 {
						if ae := action.AsError(err); ae.Code == vault.CodeFieldEditRefused {
							ae.Message = fmt.Sprintf("%s The key %s was not pressed; the %d key(s) before it were.", ae.Message, c.String(), sent)
						}
					}
					return err
				}
				if err := p.drv.Key(ctx, p.s, c, input.KeyPress); err != nil {
					return err
				}
				if fn != nil {
					// What the key left in the field is the tool's own text, when the
					// key accounts for it.
					p.noteText(ctx, fn.sess, fn.obj, fn.key, fn.text, chordText(c))
				}
				sent++
			}
		}
		r.Set("keys", strings.Join(names, " "))
		return nil
	})
	p.repeatGuard(r, "press", o.Keys+"|"+o.Target)
	return r
}

// Type types text one key at a time into the focused text field (or the
// target, focused first), without clearing or verifying. Characters a US
// keyboard lacks are inserted as an input method would. Focus is followed
// into frames; when it is not on a text field nothing is typed
// (NOT_EDITABLE): keys sent to a page body or a button trigger shortcuts.
func (p *Page) Type(ctx context.Context, o TypeOptions) *action.Result {
	return p.job(ctx, "type", o.Common, func(ctx context.Context, r *action.Result) error {
		if o.Text == "" {
			return action.InvalidArgs("type", "text", "is empty", "the text to type")
		}
		desc := "the focused element"
		if strings.TrimSpace(o.Target) != "" {
			sp, err := o.spec()
			if err != nil {
				return err
			}
			h, err := p.focus(ctx, sp, o.timeout(defaultActionTimeout))
			if err != nil {
				return err
			}
			p.noteHandle(ctx, r, h)
			desc = h.desc()
		}
		h, fs, err := p.activeElement(ctx)
		if err != nil {
			return err
		}
		if h == nil || !fs.Editable {
			if h != nil && desc == "the focused element" {
				desc = h.desc()
			}
			return action.NotEditable(desc, fs.Desc)
		}
		var f field
		_ = p.callOn(ctx, h.sess, h.obj, jsField, nil, &f)
		reportPassword(ctx, f, o.Text)
		// Typing adds to what a field holds: never into one that holds a
		// typed secret, or text the tool does not know in a tab one may have
		// reached. Each character is checked again as it goes, in case the
		// focus moved (the page may move it on by itself). An input declared
		// for a one-time code that typing is refused in may still take a
		// secret typed whole (lockCode): plainRefused is then the refusal of
		// any other text.
		var plainRefused error
		if err := p.fieldLock(ctx, nil, lockText); err != nil {
			if f.Kind != "text" || !f.OTP || ctx.Err() != nil {
				return err
			}
			if p.fieldLock(ctx, nil, lockCode) != nil {
				return err
			}
			plainRefused = err
		}
		guard := p.lockGuard(ctx, h.key, h.sess, h.obj)
		secretTyped := false
		segs := []Segment{{Text: o.Text}}
		var pin *secretPin
		sensitiveField := f.Type == "password" || f.OTP
		if p.o.TextTransform != nil {
			origins, chainOK := p.origins(ctx, h)
			pin, _ = p.pinSecret(ctx, h, origins)
			fc := FieldContext{Ref: h.label(), Role: h.role, Name: h.name, InputType: f.Type, Origins: origins, Tool: "type"}
			if segs, err = p.o.TextTransform(ctx, fc, o.Text); err != nil {
				return err
			}
			secret := false
			for _, s := range segs {
				if s.Secret && !chainOK {
					return action.SecretRefused("the frame the field is in could not be traced to the page")
				}
				if !s.Secret && plainRefused != nil {
					return plainRefused
				}
				secret = secret || s.Secret
			}
			if !secret && plainRefused != nil {
				return plainRefused
			}
			if !secret {
				pin = nil
			} else if pin == nil {
				return secretTargetChanged("the field's document could not be read")
			}
			for _, s := range segs {
				if s.Secret {
					p.rememberSecret(s.Text, s.Name, s.Kind)
					p.mu.Lock()
					p.secrets[h.key] = true
					p.mu.Unlock()
					if err := p.markSecretDoc(ctx, h.sess, h.key); err != nil {
						return err
					}
					if err := p.noteSecretField(ctx, h); err != nil {
						return err
					}
				}
			}
			if secret && p.o.SecretArmed != nil {
				if err := p.o.SecretArmed(ctx, fc); err != nil {
					return err
				}
			}
		}
		if plainRefused != nil && p.o.TextTransform == nil {
			return plainRefused
		}
		total := 0
		for _, s := range segs {
			total += utf8.RuneCountInString(sensitiveValue(f, s.Text))
		}
		pin.setTotal(total)
		dropped := 0
		defer func() {
			if dropped > 0 {
				r.AddNotice("line_breaks_dropped", fmt.Sprintf("%d line break(s) in the text were left out: %s holds a single line", dropped, desc), nil)
			}
		}()
		for _, s := range segs {
			if err := pin.check(ctx, p); err != nil {
				return err
			}
			var err error
			if s.Secret || sensitiveField {
				if !s.Secret {
					guard.sends(sensitiveValue(f, s.Text))
				}
				var n int
				n, err = p.typeSensitive(ctx, f, s.Text, pin, s.Secret, s.Kind, guard.check)
				dropped += n
				secretTyped = secretTyped || s.Secret
			} else {
				guard.sends(s.Text)
				err = p.typeChecked(ctx, s.Text, guard.check)
			}
			if err != nil {
				return err
			}
		}
		if secretTyped {
			p.noteCodeGroup(pin)
		} else {
			guard.done(ctx)
		}
		return nil
	})
}
