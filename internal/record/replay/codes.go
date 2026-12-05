package replay

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes of replay scripts. They are carried in *action.Error.
const (
	// CodeNotFound: there is no script of that name.
	CodeNotFound action.Code = "REPLAY_NOT_FOUND"
	// CodeExists: a script of that name exists and the call did not ask to replace it.
	CodeExists action.Code = "REPLAY_EXISTS"
	// CodeInvalid: the script (or what it would be made from) does not pass the checks.
	CodeInvalid action.Code = "REPLAY_SCRIPT_INVALID"
	// CodeParamMissing: a parameter the script declares was not given.
	CodeParamMissing action.Code = "REPLAY_PARAM_MISSING"
	// CodeParamInvalid: a parameter is unknown, or its value is not allowed (a literal for a
	// secret parameter, a secret value, a placeholder where none may go).
	CodeParamInvalid action.Code = "REPLAY_PARAM_INVALID"
	// CodeLocatorNotFound: a step's element could not be found again.
	CodeLocatorNotFound action.Code = "REPLAY_LOCATOR_NOT_FOUND"
	// CodeLocatorAmbiguous: a step's locators point at more than one element.
	CodeLocatorAmbiguous action.Code = "REPLAY_LOCATOR_AMBIGUOUS"
	// CodeUnexpectedPage: the page is not the one the script expects (before or after a step).
	CodeUnexpectedPage action.Code = "REPLAY_UNEXPECTED_PAGE"
	// CodeSecretDenied: a step's secret was refused (unknown, not for this site, a site the
	// agent scripted …). The step's own code says which.
	CodeSecretDenied action.Code = "REPLAY_SECRET_DENIED"
	// CodePaused: the session is paused for a person.
	CodePaused action.Code = "REPLAY_PAUSED"
	// CodeWall: a step landed on a bot check or another wall.
	CodeWall action.Code = "REPLAY_WALL"
	// CodeStepFailed: a step's tool call failed for another reason (its code is in the result).
	CodeStepFailed action.Code = "REPLAY_STEP_FAILED"
)

// Event types published on the event bus.
const (
	EventStarted = "replay.started"
	EventStep    = "replay.step"
	EventHealed  = "replay.healed"
	EventFailed  = "replay.failed"
	EventDone    = "replay.done"
)
