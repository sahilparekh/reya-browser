package action

// Error codes of the page-interaction layer: snapshots, refs, actions and
// waits. Other packages keep their own codes next to their code; these live
// here because every page tool can return them.
const (
	// CodeInvalidArgs: a parameter is missing, malformed or out of range.
	CodeInvalidArgs Code = "INVALID_ARGS"
	// CodeElementNotFound: a selector or ref matches no element.
	CodeElementNotFound Code = "ELEMENT_NOT_FOUND"
	// CodeAmbiguousTarget: a selector matches several elements and no index was given.
	CodeAmbiguousTarget Code = "AMBIGUOUS_TARGET"
	// CodeStaleRef: the ref's element was removed, or its document was replaced.
	CodeStaleRef Code = "STALE_REF"
	// CodeNotVisible: the element has no visible box.
	CodeNotVisible Code = "NOT_VISIBLE"
	// CodeNotStable: the element kept moving.
	CodeNotStable Code = "NOT_STABLE"
	// CodeNotEnabled: the element is disabled.
	CodeNotEnabled Code = "NOT_ENABLED"
	// CodeElementCovered: another element receives the pointer at the element's position.
	CodeElementCovered Code = "ELEMENT_COVERED"
	// CodeNotEditable: text was meant for something that is not a text field.
	CodeNotEditable Code = "NOT_EDITABLE"
	// CodeClearFailed: a field could not be emptied before typing.
	CodeClearFailed Code = "CLEAR_FAILED"
	// CodeTypeVerifyFailed: the field does not hold the typed text afterwards.
	CodeTypeVerifyFailed Code = "TYPE_VERIFY_FAILED"
	// CodeNotASelect: options were given for something that is not a native select.
	CodeNotASelect Code = "NOT_A_SELECT"
	// CodeOptionNotFound: a select has no option with the given value or label.
	CodeOptionNotFound Code = "OPTION_NOT_FOUND"
	// CodeNotCheckable: the requested state cannot be set (a radio cannot be unchecked).
	CodeNotCheckable Code = "NOT_CHECKABLE"
	// CodeCheckFailed: the checked state did not change after the click.
	CodeCheckFailed Code = "CHECK_FAILED"
	// CodeKeyUnknown: a key name is not known.
	CodeKeyUnknown Code = "KEY_UNKNOWN"
	// CodeSelectAllRefused: select-all was asked for while focus is not in a text field.
	CodeSelectAllRefused Code = "SELECT_ALL_REFUSED"
	// CodeNavigationFailed: the browser could not load the URL.
	CodeNavigationFailed Code = "NAVIGATION_FAILED"
	// CodeNavigationTimeout: the page did not respond in time.
	CodeNavigationTimeout Code = "NAVIGATION_TIMEOUT"
	// CodeRedirectLoop: the same address redirected elsewhere too many times.
	CodeRedirectLoop Code = "REDIRECT_LOOP"
	// CodeNoHistory: there is no history entry in that direction.
	CodeNoHistory Code = "NO_HISTORY"
	// CodeWaitTimeout: a wait condition was not met in time.
	CodeWaitTimeout Code = "WAIT_TIMEOUT"
	// CodeDocumentChanged: the page navigated while it was being read.
	CodeDocumentChanged Code = "DOCUMENT_CHANGED"
	// CodeFrameDetached: the frame holding the element was removed.
	CodeFrameDetached Code = "FRAME_DETACHED"
	// CodeTargetClosed: the tab closed during the action.
	CodeTargetClosed Code = "TARGET_CLOSED"
	// CodeEvalError: a script threw. The isolated-world layer uses the same value.
	CodeEvalError Code = "EVAL_ERROR"
	// CodeEvalTimeout: a script did not finish in time.
	CodeEvalTimeout Code = "EVAL_TIMEOUT"
	// CodeMainWorldDisabled: main-world evaluation is turned off for the session.
	CodeMainWorldDisabled Code = "MAIN_WORLD_DISABLED"
	// CodeBatchAborted: a batch step failed and the remaining steps did not run.
	CodeBatchAborted Code = "BATCH_ABORTED"
	// CodeTextRefused: the text-transform hook (secret placeholders) refused the text.
	// The hook's own error, with its specific code, is passed through when it has one.
	CodeTextRefused Code = "TEXT_REFUSED"
	// CodePageError: an unexpected failure while working on the page.
	CodePageError Code = "PAGE_ERROR"
	// CodeEvalResult: the script ran but its result cannot be returned as JSON.
	CodeEvalResult Code = "EVAL_RESULT_UNSERIALIZABLE"
	// CodeDialogOpen: a JavaScript dialog blocks the page.
	CodeDialogOpen Code = "DIALOG_OPEN"
	// CodeTabHidden: the tab is in the background and may not be brought to the front.
	CodeTabHidden Code = "TAB_HIDDEN"
	// CodeCancelled: the caller cancelled the call.
	CodeCancelled Code = "CANCELLED"
	// CodeSecretDocumentScripted: a secret is not typed into a page that agent-supplied script
	// ran on (or that such a page can reach), since that script may be waiting to copy it.
	CodeSecretDocumentScripted Code = "SECRET_DOCUMENT_SCRIPTED"
	// CodeSecretSiteCleaned: a secret was asked for on a site the agent's code had run on; the
	// site's stored data that script can reach was wiped and its tabs reloaded, so the fill can be
	// tried again on the fresh page. Nothing was typed.
	CodeSecretSiteCleaned Code = "SECRET_SITE_CLEANED"
)

// PageCodes lists the codes above, for documentation and tests.
var PageCodes = []Code{
	CodeInvalidArgs, CodeElementNotFound, CodeAmbiguousTarget, CodeStaleRef, CodeNotVisible,
	CodeNotStable, CodeNotEnabled, CodeElementCovered, CodeNotEditable, CodeClearFailed,
	CodeTypeVerifyFailed, CodeNotASelect, CodeOptionNotFound, CodeNotCheckable, CodeCheckFailed,
	CodeKeyUnknown, CodeSelectAllRefused, CodeNavigationFailed, CodeNavigationTimeout,
	CodeRedirectLoop, CodeNoHistory, CodeWaitTimeout, CodeDocumentChanged, CodeFrameDetached,
	CodeTargetClosed, CodeEvalError, CodeEvalTimeout, CodeMainWorldDisabled, CodeBatchAborted,
	CodeTextRefused, CodePageError, CodeEvalResult, CodeDialogOpen, CodeTabHidden, CodeCancelled,
	CodeSecretDocumentScripted, CodeSecretSiteCleaned,
}
