package session

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes returned by this package. They are carried in *action.Error.
const (
	// CodeNotFound: no session has this id or name (or it is closing).
	CodeNotFound action.Code = "SESSION_NOT_FOUND"
	// CodeExists: create with a name that is taken.
	CodeExists action.Code = "SESSION_EXISTS"
	// CodeLeased: a driving call, close or release by a caller that does not hold the session's
	// lease while its owner is alive.
	CodeLeased action.Code = "SESSION_LEASED"
	// CodeLimit: the session limit is reached and no session can be evicted.
	CodeLimit action.Code = "SESSION_LIMIT"
	// CodeCrashed: the session's browser died; the session must be closed and created again.
	CodeCrashed action.Code = "SESSION_CRASHED"
	// CodeNameInvalid: a session name does not match the allowed pattern.
	CodeNameInvalid action.Code = "SESSION_NAME_INVALID"
	// CodeConfigInvalid: a session option is out of range or not allowed.
	CodeConfigInvalid action.Code = "SESSION_CONFIG_INVALID"
	// CodeShuttingDown: the service is stopping and takes no new sessions.
	CodeShuttingDown action.Code = "SESSION_SHUTTING_DOWN"
	// CodePaused: the session is paused for a person; driving calls (and, for a private pause,
	// reads) are refused until it is resumed. The message says who paused it and why.
	CodePaused action.Code = "SESSION_PAUSED"
	// CodeNotPaused: a resume of a session that is not paused.
	CodeNotPaused action.Code = "SESSION_NOT_PAUSED"
	// CodeHeadless: the call needs the session's browser window, and it runs without one.
	CodeHeadless action.Code = "SESSION_HEADLESS"
)
