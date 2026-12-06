package page

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/input"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// humanDriver is what a humanized driver (input.Human) offers beyond
// input.Driver: its mode, the time its actions take, and how far its wheel
// really scrolls.
type humanDriver interface {
	Mode() input.Mode
	Budget(ctx context.Context) input.Budget
	WheelDistance(ctx context.Context, dx, dy float64) (float64, float64)
}

// WithInputMode returns ctx carrying an input mode for the page actions run
// with it (for a humanized driver; a plain driver has only one way). Empty
// keeps the driver's own mode.
func WithInputMode(ctx context.Context, m input.Mode) context.Context {
	if m == "" {
		return ctx
	}
	return withInput(ctx, func(co *input.CallOptions) { co.Mode = m })
}

// withInput returns ctx with its input call options changed by f; the
// options already in ctx (the agent's mode) are kept.
func withInput(ctx context.Context, f func(*input.CallOptions)) context.Context {
	co := input.CallOptionsFrom(ctx)
	f(&co)
	return input.WithCallOptions(ctx, co)
}

// human returns the page's driver as a humanized one, or nil.
func (p *Page) human() humanDriver {
	h, _ := p.o.Driver.(humanDriver)
	return h
}

// inputMode is the mode of input sent with ctx: the call's own, else the
// driver's; off for a plain driver.
func (p *Page) inputMode(ctx context.Context) input.Mode {
	h := p.human()
	if h == nil {
		return input.ModeOff
	}
	if m := input.CallOptionsFrom(ctx).Mode; m != "" {
		if m, err := input.ParseMode(string(m)); err == nil {
			return m
		}
	}
	return h.Mode()
}

// budget is the time input made with ctx may take; zero for a plain driver.
func (p *Page) budget(ctx context.Context) input.Budget {
	if h := p.human(); h != nil {
		return h.Budget(ctx)
	}
	return input.Budget{}
}

// atMostFast caps the input mode of ctx at fast: careful typing is too slow
// for a select's type-ahead search (the browser drops a search after a
// second between keys) and adds nothing to a date field's segments.
func (p *Page) atMostFast(ctx context.Context) context.Context {
	if p.inputMode(ctx) != input.ModeCareful {
		return ctx
	}
	return withInput(ctx, func(co *input.CallOptions) { co.Mode = input.ModeFast })
}

// exact makes a click land on the point given, for positions an agent
// chose.
func exact(ctx context.Context) context.Context {
	return withInput(ctx, func(co *input.CallOptions) { co.Exact = true })
}

// selectBudget is the extra time a select's keyboard choice may take with
// humanized typing, on top of the action's timeout.
func (p *Page) selectBudget(ctx context.Context) time.Duration {
	return p.budget(p.atMostFast(ctx)).Type(32, false)
}

// typeSensitive types a value that is (or goes into a field for) a secret.
// A single-line field drops its line breaks (never pressed, so they cannot
// submit a form); dropped is how many.
//
// A secret (secret set) goes in whole, as one input event, as a password
// manager fills a field: a page that reacts to every input (a strength meter,
// a live check sending what the field holds) never sees the value grow. The
// human rhythm stays around it: the pointer travel and focus before, the
// pause an input method takes before it commits. The one exception is a
// one-time code typed into a row of single-character boxes (codeBoxes): its
// characters go one by one, each re-checked, as the focus moves from box to
// box. Text the agent gave in clear is typed key by key, as before (checked
// before every character when a secret is in the same value, else with
// guard, the field lock's check).
func (p *Page) typeSensitive(ctx context.Context, f field, text string, pin *secretPin, secret bool, kind string, guard func(context.Context) error) (dropped int, err error) {
	if f.singleLine() {
		text = strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' {
				dropped++
				return -1
			}
			return r
		}, text)
	}
	if text == "" {
		return dropped, nil
	}
	check := pin.checkFn(p)
	if check == nil {
		check = guard
	}
	if secret && pin == nil {
		return dropped, secretTargetChanged("the field's document could not be read")
	}
	if secret && f.MaxLength != 1 {
		// Whole, in one input event, checked just before it goes.
		if check != nil {
			if err := check(ctx); err != nil {
				return dropped, err
			}
		}
		ictx := withInput(ctx, func(co *input.CallOptions) { co.Sensitive, co.Typos, co.Checkpoint = true, false, check })
		if err := p.drv.InsertText(ictx, p.s, text); err != nil {
			return dropped, err
		}
		pin.sentAll(p, text)
		return dropped, nil
	}
	if secret {
		if why := codeBoxRefusal(text, kind); why != "" {
			return dropped, action.New(vault.CodeTargetChanged, "the secret was not typed: "+why+".",
				"Nothing was typed. Only a one-time code of 4 to 8 characters is typed into a row of single-character boxes, one "+
					"box per character (a page may show such a code a character at a time; it is short-lived). Fill another "+
					"secret into an ordinary field, or ask the user to enter it.")
		}
		pin.boxMode = true
	}
	for _, r := range text {
		switch {
		case namedKeyRune(r):
			if check != nil {
				if err := check(ctx); err != nil {
					return dropped, err
				}
			}
			err = p.drv.InsertText(ctx, p.s, string(r))
		case p.human() != nil:
			// One character per call, so each is known to have gone out
			// (and where to) before the next; the driver keeps the rhythm.
			hctx := withInput(ctx, func(co *input.CallOptions) {
				co.Sensitive, co.Typos, co.Checkpoint = true, false, check
			})
			err = p.drv.TypeText(hctx, p.s, string(r))
		default:
			if check != nil {
				if err := check(ctx); err != nil {
					return dropped, err
				}
			}
			err = p.drv.TypeText(ctx, p.s, string(r))
		}
		if err != nil {
			return dropped, err
		}
		pin.sent(p, r)
	}
	return dropped, nil
}

// codeBoxRefusal says why a secret may not go into a row of
// single-character boxes, or "" when it may: it must be a one-time code (a
// code kind, or digits only when the kind is not known) of 4 to 8
// characters.
func codeBoxRefusal(text, kind string) string {
	n := utf8.RuneCountInString(text)
	if n < 4 || n > 8 {
		return "the field takes one character, and only one-time codes of 4 to 8 characters are typed into such boxes"
	}
	switch kind {
	case SecretCode:
		return ""
	case "":
		for _, r := range text {
			if r < '0' || r > '9' {
				return "the field takes one character, and only one-time codes (digits) are typed into such boxes"
			}
		}
		return ""
	}
	return "the field takes one character, and this secret is not a one-time code"
}

// namedKeyRune reports a character that typing would send as a key with a
// meaning of its own (Enter, Tab, Backspace, Escape) rather than as text.
func namedKeyRune(r rune) bool {
	if unicode.IsControl(r) {
		return true
	}
	k, _, ok := input.CharKey(r)
	return ok && utf8.RuneCountInString(k.Key) != 1
}

// singleLine reports a field that cannot hold a line break: an input (the
// focus may move between such fields only as code boxes).
func (f field) singleLine() bool { return f.Kind == "text" }

// sensitiveValue is the value a field shows after typeSensitive typed text
// into it: a single-line input drops line breaks, a text area turns a
// carriage return into a line feed.
func sensitiveValue(f field, text string) string {
	switch {
	case f.singleLine():
		return strings.NewReplacer("\r", "", "\n", "").Replace(text)
	case f.Kind == "textarea":
		return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	}
	return text
}

// checkFn returns the pin's check as a typing checkpoint, or nil without a
// pin.
func (sp *secretPin) checkFn(p *Page) func(context.Context) error {
	if sp == nil {
		return nil
	}
	return func(ctx context.Context) error { return sp.check(ctx, p) }
}

// freeText reports a field whose text is free prose: no length limit, no
// pattern or input mode, and not a password, code, address or number. Only
// such a field may get (corrected) typos in careful mode.
func (f field) freeText() bool {
	if f.MaxLength > 0 || f.OTP || f.Restricted {
		return false
	}
	switch f.Kind {
	case "textarea", "contenteditable", "ariatext":
		return true
	case "text":
		return f.Type == "" || f.Type == "text" || f.Type == "search"
	}
	return false
}
