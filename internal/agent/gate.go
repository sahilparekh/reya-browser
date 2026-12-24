package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/epoch"
	"github.com/sahilparekh/reya-browser/internal/page"
	"github.com/sahilparekh/reya-browser/internal/runtime"
	"github.com/sahilparekh/reya-browser/internal/tools"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// The gate. Masking labels a stored value where it shows; where the text is the agent's to
// write, a label answers a guess (runtime/strike.go). Two checks here keep that answer from
// being asked in bulk or for free:
//
//   - what a call sends: the arguments of every tool call are looked through for the whole
//     value of a stored secret, in any spelling masking knows. A call that holds one is refused
//     before anything runs, with one error that says nothing of which secret or where, and a
//     strike is recorded: an agent that sends a value, or a list of guesses with the value
//     among them, learned it somewhere or is searching for it. A placeholder is not a value.
//     One place is left out: the address a call opens, when it is on the secret's own site and
//     the value is too long to be guessed (ownAddresses). Some sign-in pages take a key there.
//   - what a call returns: a result that holds a stored value is judged by the place its text
//     came from (the document it was read from, the page the tab shows). Where that is one of
//     the secret's own sites the value is labelled. Anywhere else the whole result is replaced
//     by SECRET_OUTPUT_WITHHELD and the tab is struck, a tab under the secret rules like any
//     other. What a result lists of other tabs (their addresses and titles, their downloads)
//     is judged by those tabs, not by the one the call was for.
//
// User names and one-time codes are labelled and never counted.

// refusedInput is the one error for a call whose arguments held a stored value.
func refusedInput() error {
	return action.New(vault.CodeInputRefused,
		"this call was refused before anything ran: its arguments hold the value of a stored secret. Nothing was sent to a page. The event is recorded for the user, and repeated events lock the secret",
		vault.Hint(vault.CodeInputRefused))
}

// collectStrings collects every string of a decoded arguments value, names of members included.
func collectStrings(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		*out = append(*out, t)
	case json.Number:
		*out = append(*out, t.String())
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			*out = append(*out, k)
			collectStrings(t[k], out)
		}
	case []any:
		for _, x := range t {
			collectStrings(x, out)
		}
	}
}

// inputNames returns the stored secrets whose whole value the arguments hold.
func (a *Agent) inputNames(args []byte) []string {
	t := bytes.TrimSpace(args)
	if len(t) == 0 || string(t) == "null" {
		return nil
	}
	names := a.svc.RawNames(t)
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err == nil {
		var ss []string
		collectStrings(v, &ss)
		for _, n := range a.svc.StrictNames(strings.Join(ss, "\n")) {
			if i := sort.SearchStrings(names, n); i == len(names) || names[i] != n {
				names = append(names, n)
				sort.Strings(names)
			}
		}
	}
	return names
}

// refusedNames returns the stored secrets whose value the arguments of a call to tool hold where
// it may not stand: anywhere but in an address to open on the secret's own site.
func (a *Agent) refusedNames(tool string, args []byte) []string {
	names := a.inputNames(args)
	if len(names) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil || !a.ownAddresses(tool, m) {
		return names
	}
	rest, err := json.Marshal(m)
	if err != nil {
		return names
	}
	return a.inputNames(rest)
}

// ownAddresses empties, in the arguments of a call to tool, each address the call opens that
// holds stored values and may be sent them (runtime.Service.OwnAddress), and reports whether
// there was one.
func (a *Agent) ownAddresses(tool string, args map[string]any) bool {
	switch tool {
	case "open", "tabs", "human":
		s, _ := args["url"].(string)
		if s == "" || !a.svc.OwnAddress(page.NormalizeURL(s), a.svc.StrictNames(s)) {
			return false
		}
		args["url"] = ""
		return true
	case "batch":
		found := false
		steps, _ := args["steps"].([]any)
		for _, st := range steps {
			m, _ := st.(map[string]any)
			name, _ := m["tool"].(string)
			sa, _ := m["args"].(map[string]any)
			if name != "batch" && sa != nil && a.ownAddresses(name, sa) {
				found = true
			}
		}
		return found
	}
	return false
}

// guardInput wraps a handler with the check of what a call sends. The refusal is written to the
// action log by next's own logging, with the arguments left out.
func (a *Agent) guardInput(logged func(tools.Handler) tools.Handler, h tools.Handler) tools.Handler {
	run := logged(h)
	refuse := logged(func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
		return a.fail(ctx, c, refusedInput())
	})
	return func(ctx context.Context, c *tools.Call) (*tools.Result, error) {
		// The name a client gave itself is repeated in lists of sessions (who holds a lease).
		a.svc.Wrote(CallerOf(ctx, c).Owner)
		ctx = context.WithValue(ctx, genKey{}, a.svc.StrikeGen())
		// The clock of known values is read before the arguments are judged: what the call
		// stores of them is stamped with this count, and its result is held to it (finish).
		known := a.svc.Known()
		cs := &callStamp{began: known.Now()}
		cs.at.Store(cs.began)
		ctx = epoch.With(context.WithValue(ctx, stampKey{}, cs), cs.began)
		names := a.refusedNames(c.Tool, c.Args)
		if len(names) == 0 {
			res, err := run(ctx, c)
			// A value that became known while the call ran was not there when the arguments
			// were judged. They are judged again now, as they would have been had the call
			// come a moment later: a call that holds the value is a strike all the same. What
			// the call returns is not changed by it, so the strike answers nothing.
			if !known.Fresh(cs.began) {
				if late := a.refusedNames(c.Tool, c.Args); len(late) > 0 {
					a.svc.InputStrike(c.Session, late)
				}
			}
			return res, err
		}
		a.svc.InputStrike(c.Session, names)
		c2 := *c
		c2.Args = json.RawMessage(`{"withheld":true}`)
		return refuse(ctx, &c2)
	}
}

// gate judges the result of a call on b before it leaves (see the top of this file) and returns
// what to return: res, or the withheld error in its place. gen is the session's strike count
// when the call began: a strike during the call, from the page engine or from here, withholds
// the result whole.
func (a *Agent) gate(b *runtime.Browser, res *tools.Result, gen uint64) *tools.Result {
	rt := b.Session()
	b.SweepTabs()
	// A struck tab is closed once the call's work in it is over.
	defer b.CloseStruck()
	if res != nil && res.Error != nil && res.Error.Code == vault.CodeOutputWithheld {
		return withheldResult(res) // the error as it is worded here, whatever carried it
	}
	if res != nil {
		tab := res.Tab
		if tab == "" {
			tab = b.Tabs.ActiveTab()
		}
		// What the result lists of the session's other tabs was judged with them, just now:
		// each by its own address and title. What may be shown there is labelled. What struck
		// its own tab is not held against the tab the call was for as well (one text, one
		// strike), and the result is withheld while that tab is open.
		shown, struck := b.HeldTabTexts(tab)
		if len(a.svc.RawNames(a.resultRaw(res, shown))) > 0 {
			rest := a.resultRaw(res, append(shown, struck...))
			if (len(a.svc.RawNames(rest)) > 0 && !b.Judge(tab, rest)) || b.StruckOpen() {
				return withheldResult(res)
			}
		}
	}
	if rt.StrikeGen() != gen {
		return withheldResult(res)
	}
	return res
}

// resultNames returns the stored secrets whose whole value a result holds, in any of its
// strings (its image apart). The texts in apart are left out wherever the result repeats them:
// they are accounted for by where they came from.
func (a *Agent) resultNames(res *tools.Result, apart []string) []string {
	return a.svc.RawNames(a.resultRaw(res, apart))
}

// resultRaw is a result as the gate looks through it: encoded, its image apart, with the
// texts in apart left out wherever it repeats them.
func (a *Agent) resultRaw(res *tools.Result, apart []string) []byte {
	c := *res
	c.Image = nil
	raw, err := json.Marshal(&c)
	if err != nil {
		return nil // maskResult drops data it cannot walk
	}
	for _, s := range apart {
		if enc, err := json.Marshal(s); err == nil && len(enc) > 2 {
			raw = bytes.ReplaceAll(raw, enc[1:len(enc)-1], []byte(" "))
		}
	}
	// A name or a setting an agent gave that holds a value is no text of a page: it is
	// counted against the secret by itself and shown as withheld (runtime/written.go).
	return a.svc.DropWritten(raw)
}

// withheldResult is the result a withheld one is replaced by: the error, and the tab the call
// was for. Nothing else of the result is kept.
func withheldResult(res *tools.Result) *tools.Result {
	out := errResult(runtime.WithheldError())
	if res != nil {
		out.Session, out.Tab = res.Session, res.Tab
	}
	return out
}

// shownURL is tabURL as an agent may see it (runtime.Browser.Shown), for the action log.
func shownURL(b *runtime.Browser, tab string) string {
	if tab == "" {
		tab = b.Tabs.ActiveTab()
	}
	u := tabURL(b, tab)
	return b.ShownAt(tab, u, u)
}
