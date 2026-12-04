package supervisor

import "github.com/reya-ai/reya-browser/internal/action"

// CodeClosed: the session's browser was closed (by Close, or by its user in
// a visible window) and is not coming back.
const CodeClosed action.Code = "BROWSER_CLOSED"
