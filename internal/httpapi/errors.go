package httpapi

import (
	"net/http"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/cluster"
	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/session"
	"github.com/sahilparekh/reya-browser/internal/tools"
)

// Error codes owned by the HTTP API. Tool errors keep their own codes; these cover what happens
// before a tool runs.
const (
	// CodeClientRequired: the route needs the client id header from a client handshake.
	CodeClientRequired action.Code = "CLIENT_REQUIRED"
	// CodeClientUnknown: the client id was never issued, expired, or was ended.
	CodeClientUnknown action.Code = "CLIENT_UNKNOWN"
	// CodeOperatorOnly: the route takes the operator token; the agent token is refused.
	CodeOperatorOnly action.Code = "OPERATOR_ONLY"
	// CodeAgentOnly: the route takes the agent token; the operator token is refused.
	CodeAgentOnly action.Code = "AGENT_ONLY"
	// CodeBusy: too many calls, clients or streams at once.
	CodeBusy action.Code = "API_BUSY"
	// CodeRouteNotFound: no route has this path.
	CodeRouteNotFound action.Code = "ROUTE_NOT_FOUND"
	// CodeMethodNotAllowed: the route exists but not for this method.
	CodeMethodNotAllowed action.Code = "METHOD_NOT_ALLOWED"
	// CodeUnsupportedMediaType: a request body that is not JSON.
	CodeUnsupportedMediaType action.Code = "UNSUPPORTED_MEDIA_TYPE"
	// CodeBodyTooLarge: the request body is over the route's limit.
	CodeBodyTooLarge action.Code = "BODY_TOO_LARGE"
	// CodeHostSecretsOff: secrets were handed over, but the secrets source does not include the host.
	CodeHostSecretsOff action.Code = "HOST_SECRETS_OFF"
)

// statusFor maps an error code onto an HTTP status. Codes that describe the outcome of the work a
// tool did (an element not found, a wait that timed out) are answered with 200 and ok:false: the
// request worked, the page did not cooperate. Only codes about the request itself, the caller's
// identity or the service get their own status.
func statusFor(code action.Code) int {
	switch code {
	case "":
		return http.StatusOK
	case tools.CodeInvalidParams, CodeClientRequired:
		return http.StatusBadRequest
	case tools.CodeUnauthorized:
		return http.StatusUnauthorized
	case tools.CodeForbiddenOrigin, CodeOperatorOnly, CodeAgentOnly, tools.CodeHumanOnly, tools.CodeToolDisabled,
		CodeTLSRequired, CodeRemoteKeyRequired, CodeOperatorLocalOnly, session.CodeProfileNotAllowed,
		cluster.CodeTenantNotAllowed:
		return http.StatusForbidden
	case cluster.CodeFrontKeyInUse:
		return http.StatusConflict
	case tools.CodeUnknownTool, session.CodeNotFound, CodeClientUnknown, CodeRouteNotFound:
		return http.StatusNotFound
	case CodeMethodNotAllowed:
		return http.StatusMethodNotAllowed
	case tools.CodeTimeout:
		return http.StatusRequestTimeout
	case session.CodeLeased, session.CodeExists, profile.CodeInUse, CodeHostSecretsOff,
		session.CodePaused, session.CodeNotPaused, session.CodeHeadless:
		return http.StatusConflict
	case CodeBodyTooLarge:
		return http.StatusRequestEntityTooLarge
	case CodeUnsupportedMediaType:
		return http.StatusUnsupportedMediaType
	case CodeBusy, session.CodeLimit, CodeRateLimited, CodeAuthLocked:
		return http.StatusTooManyRequests
	case tools.CodeInternal:
		return http.StatusInternalServerError
	case tools.CodeNotImplemented:
		return http.StatusNotImplemented
	case tools.CodeServiceUnavailable, session.CodeShuttingDown, cluster.CodeNoNodeAvailable:
		return http.StatusServiceUnavailable
	case cluster.CodeNodeUnreachable:
		return http.StatusBadGateway
	case cluster.CodeSessionOnNode:
		return http.StatusConflict
	}
	return http.StatusOK
}

// statusClientClosed is the conventional status for a request the client gave up on. The client
// never reads it; it shows in logs. It is used only when the request's own context ended: a tool
// that reports CANCELLED for its own reasons answers a waiting client with a normal envelope.
const statusClientClosed = 499

func fail(code action.Code, msg, hint string) *tools.Result {
	return tools.ErrorResult(action.New(code, msg, hint))
}
