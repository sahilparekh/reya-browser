package tools

import "github.com/sahilparekh/reya-browser/internal/action"

// Error codes owned by the tool layer. They are stable: agents and scripts branch on them.
const (
	// CodeInvalidParams: arguments fail the tool's schema (unknown key, wrong type, bad enum value).
	CodeInvalidParams action.Code = "INVALID_PARAMS"
	// CodeUnknownTool: no tool has this name.
	CodeUnknownTool action.Code = "UNKNOWN_TOOL"
	// CodeToolDisabled: the tool exists but this server was started without it.
	CodeToolDisabled action.Code = "TOOL_DISABLED"
	// CodeHumanOnly: the operation is reserved for a human operator at the terminal or dashboard.
	CodeHumanOnly action.Code = "HUMAN_ONLY"
	// CodeNotImplemented: the tool or action is declared but not available in this build.
	CodeNotImplemented action.Code = "NOT_IMPLEMENTED"
	// CodeInternal: an unexpected failure inside the service.
	CodeInternal action.Code = "INTERNAL"
	// CodeServiceUnavailable: the background service could not be started or reached.
	CodeServiceUnavailable action.Code = "SERVICE_UNAVAILABLE"
	// CodeServiceVersionMismatch: the client and the background service disagree on the API.
	CodeServiceVersionMismatch action.Code = "SERVICE_VERSION_MISMATCH"
	// CodeUnauthorized: the API token is missing or wrong.
	CodeUnauthorized action.Code = "UNAUTHORIZED"
	// CodeForbiddenOrigin: the request's Host or Origin is not allowed.
	CodeForbiddenOrigin action.Code = "FORBIDDEN_ORIGIN"
	// CodeCancelled: the client cancelled the call.
	CodeCancelled action.Code = "CANCELLED"
	// CodeTimeout: a generic timeout; packages may use more specific codes.
	CodeTimeout action.Code = "TIMEOUT"
	// CodeResultTooLarge: the result exceeds limits and could not be saved to a file.
	CodeResultTooLarge action.Code = "RESULT_TOO_LARGE"
)
