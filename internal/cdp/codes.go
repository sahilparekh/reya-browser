package cdp

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes returned by this package. Every error that leaves a Session or a
// Conn is an *action.Error carrying one of these codes, so the action layer can
// pass it to an agent unchanged or map it to a more specific code (for example
// CodeSessionDetached to TAB_CLOSED).
const (
	// CodeDisconnected means the connection to the browser is gone: the
	// browser exited, the pipe closed, or Close was called.
	CodeDisconnected action.Code = "CDP_DISCONNECTED"

	// CodeTimeout means the browser did not answer a call before the
	// caller's deadline or the default call timeout.
	CodeTimeout action.Code = "CDP_TIMEOUT"

	// CodeProtocolError means the browser answered with an error, or sent
	// something this client cannot accept (a malformed or oversized message).
	CodeProtocolError action.Code = "CDP_PROTOCOL_ERROR"

	// CodeSessionDetached means the target behind the session went away
	// (tab closed, frame removed, worker ended) while the call was pending or
	// before it was made.
	CodeSessionDetached action.Code = "CDP_SESSION_DETACHED"

	// CodePolicyDenied means the stealth call policy refused to send the
	// method because pages can detect it, or because the call lacked the grant
	// it needs. Nothing was written to the browser.
	CodePolicyDenied action.Code = "CDP_POLICY_DENIED"

	// CodeMainWorldRefused means a call needed the page's main world and the
	// session runs at the strict stealth level, where main-world access is
	// refused even with a grant.
	CodeMainWorldRefused action.Code = "STEALTH_MAIN_WORLD_REFUSED"
)
