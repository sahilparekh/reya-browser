package network

import (
	"fmt"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Error codes owned by the network package. They are carried in *action.Error.
const (
	// CodeRequestNotFound: the request id is unknown or was evicted.
	CodeRequestNotFound action.Code = "NET_REQUEST_NOT_FOUND"
	// CodeBodyUnavailable: the body is pending, absent, not retained, or gone from the browser.
	CodeBodyUnavailable action.Code = "NET_BODY_UNAVAILABLE"
	// CodeBodyTooLarge: the body does not fit the inline budget, or is over the stored-body cap.
	CodeBodyTooLarge action.Code = "NET_BODY_TOO_LARGE"
	// CodeBadFilter: a filter parameter does not parse.
	CodeBadFilter action.Code = "NET_BAD_FILTER"
	// CodeCursorExpired: updates after the cursor were dropped from retention. Results are still returned.
	CodeCursorExpired action.Code = "NET_CURSOR_EXPIRED"
	// CodePathNotAllowed: a save or export path resolves outside the allowed directories.
	CodePathNotAllowed action.Code = "NET_PATH_NOT_ALLOWED"
	// CodeExportFailed: writing an export or a saved body failed.
	CodeExportFailed action.Code = "NET_EXPORT_FAILED"
	// CodeRuleInvalid: an interception rule is malformed.
	CodeRuleInvalid action.Code = "NET_RULE_INVALID"
	// CodeRuleNotFound: no interception rule has that id.
	CodeRuleNotFound action.Code = "NET_RULE_NOT_FOUND"
	// CodeTooManyWaiters: too many long-polls are waiting on one session at once.
	CodeTooManyWaiters action.Code = "NET_TOO_MANY_WAITERS"
	// CodeClosed: the recorder or router was closed with its session.
	CodeClosed action.Code = "NET_CLOSED"
)

func badFilter(format string, args ...any) *action.Error {
	return action.New(CodeBadFilter, fmt.Sprintf(format, args...),
		"url accepts a substring, a glob (* ** ? {a,b}) or /regex/; status accepts 200, 2xx, 400-599, 2xx-3xx, !2xx, failed, pending; "+
			"since/until accept RFC3339, -30s/-5m or a cursor n123")
}

func notFound(id, oldest string) *action.Error {
	hint := "List requests with network(action=list) and use an id from the result."
	if oldest != "" {
		hint = fmt.Sprintf("%s is not in the retained window (oldest %s); use scope=session, or export a HAR earlier next time.", id, oldest)
	}
	return action.New(CodeRequestNotFound, "no request "+id, hint)
}

func closedErr() *action.Error {
	return action.New(CodeClosed, "network capture for this session has stopped",
		"The session was closed; open a new session to capture traffic.")
}
