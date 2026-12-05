package action

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Constructors for the page-interaction errors. Each one fills in the message
// and an actionable hint, so every package that reports these codes says the
// same thing in the same words. Element descriptions are short: a ref, a role
// and a quoted name, such as `@e7 button "Continue"`.

// Describe returns a short element description from its parts; empty parts
// are left out.
func Describe(ref, role, name string) string {
	var parts []string
	if ref != "" {
		parts = append(parts, ref)
	}
	if role != "" {
		parts = append(parts, role)
	}
	if name != "" {
		parts = append(parts, fmt.Sprintf("%q", clip(name, 60)))
	}
	if len(parts) == 0 {
		return "the element"
	}
	return strings.Join(parts, " ")
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// InvalidArgs reports a bad parameter.
func InvalidArgs(tool, field, problem, expected string) *Error {
	msg := fmt.Sprintf("%s: %s %s", tool, field, problem)
	if field == "" {
		msg = fmt.Sprintf("%s: %s", tool, problem)
	}
	return New(CodeInvalidArgs, msg, "Expected "+expected+".")
}

// ElementNotFound reports a target that matches nothing. candidates are
// descriptions of similar elements from the latest snapshot.
func ElementNotFound(target string, candidates []string) *Error {
	hint := "Take a snapshot and use a ref from it."
	if len(candidates) > 0 {
		hint = "Closest: " + strings.Join(candidates, ", ") + ". Use a ref from the latest snapshot."
	}
	return New(CodeElementNotFound, "No element matches "+target, hint)
}

// AmbiguousTarget reports a selector that matches several elements.
func AmbiguousTarget(target string, n int, refs []string) *Error {
	return New(CodeAmbiguousTarget, fmt.Sprintf("%s matches %d elements", target, n),
		fmt.Sprintf("Use one of %s, or pass nth.", strings.Join(refs, ", ")))
}

// StaleRemoved reports a ref whose element was removed from the page.
func StaleRemoved(ref string) *Error {
	return New(CodeStaleRef, ref+" is from a removed element",
		"Take a new snapshot and use its refs.")
}

// StaleNavigated reports a ref from a document that was replaced.
func StaleNavigated(ref, url string) *Error {
	msg := ref + " is from the page before navigation"
	if url != "" {
		msg += " to " + url
	}
	return New(CodeStaleRef, msg, "Take a new snapshot and use its refs.")
}

// StaleUnknown reports a ref this tab never handed out.
func StaleUnknown(ref string) *Error {
	return New(CodeStaleRef, ref+" is not a ref of this tab",
		"Refs belong to the tab whose snapshot listed them. Take a new snapshot of this tab and use its refs.")
}

// NotVisible reports an element without a usable box. why is a short reason
// such as "zero size" or "off-screen".
func NotVisible(desc, why string) *Error {
	return New(CodeNotVisible, fmt.Sprintf("%s is not visible (%s)", desc, why),
		"It may be in a collapsed section or off-screen; open or scroll to it, or check the snapshot.")
}

// NotStable reports an element that kept moving.
func NotStable(desc string, ms int64) *Error {
	return New(CodeNotStable, fmt.Sprintf("%s kept moving for %dms", desc, ms),
		"Wait for the animation to finish (wait, then retry).")
}

// NotEnabled reports a disabled element. requiredEmpty names required fields
// of the same form that are still empty.
func NotEnabled(desc string, requiredEmpty []string) *Error {
	hint := "Something on the page must enable it first; check the snapshot for a step you missed."
	if len(requiredEmpty) > 0 {
		hint = "Fill the required fields first: " + strings.Join(requiredEmpty, ", ") + "."
	}
	return New(CodeNotEnabled, desc+" is disabled", hint)
}

// Covered reports an element that another element hides from the pointer.
// blocker is the covering element's description (ideally with its ref) and
// container names the dialog or region it belongs to, if any.
func Covered(desc, targetRef, blocker, blockerRef, container string) *Error {
	msg := fmt.Sprintf("%s is covered by %s", desc, blocker)
	if container != "" {
		msg += " (" + container + ")"
	}
	first := "the covering element"
	if blockerRef != "" {
		first = blockerRef
	}
	hint := "Click " + first
	if container != "" {
		hint += " (or close the " + container + ")"
	}
	hint += " first, then retry"
	if targetRef != "" {
		hint += " " + targetRef
	}
	return New(CodeElementCovered, msg, hint+".")
}

// NotEditable reports text meant for something that is not a text field.
func NotEditable(desc, focusDesc string) *Error {
	msg := desc + " is not a text field"
	if focusDesc != "" {
		msg += "; focus is on " + focusDesc
	}
	return New(CodeNotEditable, msg+". Nothing was typed.",
		"If it opens a list, click it and then click the option; if a text box is inside, use that box's ref.")
}

// ClearFailed reports a field that kept text after clearing.
func ClearFailed(desc string, remaining int) *Error {
	return New(CodeClearFailed, fmt.Sprintf("Could not clear %s (%d chars remain); nothing was typed.", desc, remaining),
		"Use append to add to the text, or select the text with a key press first.")
}

// TypeVerifyFailed reports a field that does not show the typed text.
func TypeVerifyFailed(desc, shown string, maxLength int) *Error {
	hint := "The page may limit or reject input; try typing slowly (per key) or check the field's format."
	if maxLength > 0 {
		hint = fmt.Sprintf("The field accepts at most %d characters; shorten the text.", maxLength)
	}
	return New(CodeTypeVerifyFailed, fmt.Sprintf("%s shows %q after typing", desc, clip(shown, 60)), hint)
}

// NotASelect reports options given for a custom widget.
func NotASelect(desc, ref, role string) *Error {
	what := "a custom widget"
	if role != "" {
		what = "a " + role
	}
	target := "it"
	if ref != "" {
		target = ref
	}
	return New(CodeNotASelect, fmt.Sprintf("%s is %s, not a native <select>", desc, what),
		fmt.Sprintf("Click %s to open the list, then click the option's ref.", target))
}

// OptionNotFound reports a value a select does not offer.
func OptionNotFound(value, desc string, options []string) *Error {
	hint := "The list has no options."
	if len(options) > 0 {
		if len(options) > 10 {
			options = append(options[:10:10], "…")
		}
		hint = "Options: " + strings.Join(options, ", ") + "."
	}
	return New(CodeOptionNotFound, fmt.Sprintf("No option %q in %s", value, desc), hint)
}

// NotCheckable reports a state that cannot be set, such as unchecking a radio.
func NotCheckable(desc string) *Error {
	return New(CodeNotCheckable, desc+" cannot be unchecked", "Select another radio in the group.")
}

// CheckFailed reports a checked state that did not change.
func CheckFailed(desc, state, labelRef string) *Error {
	hint := "It may toggle through its label or another control; check the snapshot."
	if labelRef != "" {
		hint = "It may toggle through its label; click " + labelRef + "."
	}
	return New(CodeCheckFailed, fmt.Sprintf("%s is still %s after clicking", desc, state), hint)
}

// KeyUnknown reports a key name that is not known.
func KeyUnknown(key string, suggestions []string) *Error {
	hint := "Use names such as Enter, Tab, Escape, ArrowDown, Control+A or a single character."
	if len(suggestions) > 0 {
		hint = "Did you mean " + strings.Join(suggestions, ", ") + "?"
	}
	return New(CodeKeyUnknown, fmt.Sprintf("Unknown key %q", key), hint)
}

// SelectAllRefused reports select-all while focus is not in a text field.
func SelectAllRefused(focusDesc string) *Error {
	if focusDesc == "" {
		focusDesc = "the page"
	}
	return New(CodeSelectAllRefused, "Focus is on "+focusDesc+", not a text field; select-all would select the whole page",
		"fill already replaces a field's text; to select text in a field, focus that field first.")
}

// NavigationFailed reports a load the browser refused or could not do.
func NavigationFailed(url, netErr string) *Error {
	hint := "Check the URL and that the site is reachable from this machine."
	switch {
	case strings.Contains(netErr, "NAME_NOT_RESOLVED"):
		hint = "Check the host name; it does not resolve."
	case strings.Contains(netErr, "CERT_VERIFIER_CHANGED"):
		hint = "The browser was reconfiguring its certificate checks (it does this shortly after starting) and dropped the request before any response; nothing loaded. Open the URL again."
	case strings.Contains(netErr, "CERT"):
		hint = "The site's certificate is invalid."
	case strings.Contains(netErr, "ABORTED"):
		hint = "A download or a script redirect may have taken over; see the notices."
	case strings.Contains(netErr, "CONNECTION_REFUSED"):
		hint = "Nothing answers at that address; check the host and port."
	}
	return New(CodeNavigationFailed, fmt.Sprintf("Could not open %s: %s", url, netErr), hint)
}

// NavigationTimeout reports a page that did not respond in time.
func NavigationTimeout(url string, seconds float64) *Error {
	return New(CodeNavigationTimeout, fmt.Sprintf("%s did not respond within %gs", url, seconds),
		"Retry, or wait for the URL to change; the page may be slow or blocked.")
}

// RedirectLoop reports an address that keeps redirecting to the same place.
func RedirectLoop(url string, n int, landed string) *Error {
	return New(CodeRedirectLoop, fmt.Sprintf("%s was tried %d times and redirected to %s each time", url, n, landed),
		fmt.Sprintf("That address does not open directly; use a link or button on %s, or pass force.", landed))
}

// NoHistory reports back or forward at the end of the history.
func NoHistory(direction string) *Error {
	return New(CodeNoHistory, "No "+direction+" history entry", "Open a URL instead.")
}

// WaitTimeout reports a wait condition that was not met.
func WaitTimeout(condition string, ms int64, url, title string) *Error {
	return New(CodeWaitTimeout, fmt.Sprintf("%s not met after %dms (url %s, title %q)", condition, ms, url, clip(title, 60)),
		"Take a snapshot to see what the page shows.")
}

// DocumentChanged reports a navigation while the page was being read.
func DocumentChanged() *Error {
	return New(CodeDocumentChanged, "The page navigated while being read", "Retry the snapshot.")
}

// FrameDetached reports a ref whose frame was removed.
func FrameDetached(ref string) *Error {
	return New(CodeFrameDetached, "The frame holding "+ref+" was removed", "Take a new snapshot.")
}

// TargetClosed reports a tab that closed during the action.
func TargetClosed(tab string) *Error {
	if tab == "" {
		tab = "The tab"
	} else {
		tab = "Tab " + tab
	}
	return New(CodeTargetClosed, tab+" was closed", "List the tabs and switch to another one.")
}

// EvalError reports a script exception; first is its first line.
func EvalError(first string, isolated bool) *Error {
	hint := "Fix the script and retry."
	if isolated {
		hint = "It ran in an isolated world, where page globals are not visible; the DOM is shared. Use world main only if you need page globals."
	}
	return New(CodeEvalError, first, hint)
}

// EvalTimeout reports a script that ran too long.
func EvalTimeout(ms int64) *Error {
	return New(CodeEvalTimeout, fmt.Sprintf("Script did not finish in %dms", ms),
		"Make the script shorter, or raise timeout_ms.")
}

// MainWorldDisabled reports a main-world script when the session forbids it.
func MainWorldDisabled() *Error {
	return New(CodeMainWorldDisabled, "Main-world evaluation is disabled for this session",
		"Use the isolated world (the DOM is shared), or enable main-world access in the session configuration.")
}

// BatchAborted wraps the error of a failed batch step.
func BatchAborted(i int, tool string, step *Error) *Error {
	code := Code("")
	hint := "Fix the step and run the remaining steps."
	if step != nil {
		code = step.Code
		if step.Hint != "" {
			hint = step.Hint
		}
	}
	msg := fmt.Sprintf("Step %d (%s) failed: %s", i, tool, code)
	if step != nil && step.Message != "" {
		msg += ": " + step.Message
	}
	var cause error
	if step != nil {
		cause = step
	}
	return Wrap(cause, CodeBatchAborted, msg, hint)
}

// EvalResultUnserializable reports a script result that is not JSON data
// (a DOM node, a window, a cyclic object).
func EvalResultUnserializable(detail string) *Error {
	msg := "The script ran, but its result cannot be returned as JSON"
	if detail != "" {
		msg += " (" + clip(detail, 80) + ")"
	}
	return New(CodeEvalResult, msg,
		"Return plain data: pick the fields you need (for example el.textContent or {href: a.href}), or JSON.stringify the result.")
}

// DialogOpen reports a JavaScript dialog that blocks the page.
func DialogOpen(message string) *Error {
	msg := "A JavaScript dialog is open and blocks the page"
	if message != "" {
		msg += ": " + strconv.Quote(clip(message, 100))
	}
	return New(CodeDialogOpen, msg, "Accept or dismiss the dialog first, then retry.")
}

// WaitTimeoutDialog reports a wait that timed out while a JavaScript dialog
// blocked the page, so the condition could not be checked.
func WaitTimeoutDialog(condition string, ms int64, message string) *Error {
	e := DialogOpen(message)
	return New(CodeWaitTimeout, fmt.Sprintf("Waited %dms for %s; a JavaScript dialog blocks the page", ms, condition), e.Hint)
}

// TabHidden reports input refused because the tab is in the background.
func TabHidden(tab string) *Error {
	if tab == "" {
		tab = "the tab"
	}
	return New(CodeTabHidden, tab+" is in the background, where the browser does not deliver input",
		"Switch to the tab first, or allow the session to bring tabs to the front.")
}

// SecretDocumentScripted refuses a secret for a field on a site where the agent ran script or
// rewrote responses earlier in the session (or for a tab that can reach such a site). where
// names the site ("" when it cannot be told).
func SecretDocumentScripted(where string) *Error {
	if where == "" {
		where = "a site this field can be reached from"
	}
	return New(CodeSecretDocumentScripted,
		"no secret is typed here: the agent has run script or rewritten responses on "+where+" in this session, and that code could copy the value",
		"Type the secret in a new session (session create) before running any script (eval) or adding mock or modify routes there.")
}

// SecretSiteCleaned reports that the sites where the agent's code had run were cleaned before a
// secret was typed there: their service workers, caches and script-reachable storage were wiped
// (cookies kept), the agent's rewriting routes removed, and their tabs replaced by fresh ones at
// the same addresses (reopened maps each old tab label to its new one; closed lists the popups
// they had opened, which were closed). Nothing was typed; the element refs of those tabs are gone.
func SecretSiteCleaned(sites []string, reopened map[string]string, closed []string) *Error {
	where := strings.Join(sites, ", ")
	if where == "*" {
		where = "every site open or seen in this session"
	}
	msg := "nothing was typed yet: the agent had run script or rewritten responses on " + where +
		", so it was cleaned (service workers, caches and stored data wiped, cookies kept, the agent's mock and modify routes removed) and its tabs were reopened fresh"
	if len(reopened) > 0 {
		olds := make([]string, 0, len(reopened))
		for o := range reopened {
			olds = append(olds, o)
		}
		sort.Strings(olds)
		moves := make([]string, 0, len(olds))
		for _, o := range olds {
			moves = append(moves, o+" is now "+reopened[o])
		}
		msg += "; tab labels changed: " + strings.Join(moves, ", ")
	}
	if len(closed) > 0 {
		msg += "; popups they had opened were closed: " + strings.Join(closed, ", ")
	}
	return New(CodeSecretSiteCleaned, msg,
		"Take a snapshot of the reopened page, then fill the secret again with the new refs; until then mock and modify routes are refused, and running eval on that site marks it again.")
}

// SecretSiteCleanFailed reports that cleaning a site the agent's code had run on failed, so the
// secret is still refused there. why says which step failed.
func SecretSiteCleanFailed(sites []string, why string) *Error {
	where := strings.Join(sites, ", ")
	if where == "" {
		where = "the sites this field can be reached from"
	}
	return New(CodeSecretDocumentScripted,
		"no secret is typed here: the agent has run script or rewritten responses on "+where+", and cleaning it failed ("+why+")",
		"Type the secret in a new session on a fresh profile, or ask the user to clear the site's mark with `reya-browser profile unmark`.")
}

// Cancelled reports a call the caller cancelled.
func Cancelled() *Error {
	return New(CodeCancelled, "the call was cancelled", "Retry when ready.")
}

// ClearFailedSecret is ClearFailed for a field holding a secret: it does
// not say how much text remains.
func ClearFailedSecret(desc string) *Error {
	return New(CodeClearFailed, "Could not clear "+desc+"; nothing was typed.",
		"Use append to add to the text, or select the text with a key press first.")
}

// SecretRefused reports secret text that may not be typed where focus is.
func SecretRefused(why string) *Error {
	return New(CodeTextRefused, "Secret text was not typed: "+why,
		"Focus the field the secret belongs to (pass its ref as target) and retry.")
}
