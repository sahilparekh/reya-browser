package targets

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes returned by Manager.Check.
const (
	// CodeTabCrashed means the tab's renderer crashed. Loading a URL in it
	// (or reloading) brings it back; until then actions on it fail.
	CodeTabCrashed action.Code = "TAB_CRASHED"
	// CodeTabClosed means the tab (or frame or worker) is gone.
	CodeTabClosed action.Code = "TAB_CLOSED"
)

// CodeNavigationFailed: the browser could not load the URL (the error text
// comes from the browser, such as net::ERR_NAME_NOT_RESOLVED).
const CodeNavigationFailed action.Code = "NAVIGATION_FAILED"

// CodeInvalidArgs: the options of a call contradict each other.
const CodeInvalidArgs action.Code = "INVALID_ARGS"
