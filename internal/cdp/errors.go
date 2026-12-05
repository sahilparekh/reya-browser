package cdp

import (
	"context"
	"errors"
	"fmt"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Sentinel errors. Errors returned by this package wrap them, so callers can
// test with errors.Is even though the outer value is an *action.Error.
var (
	// ErrDisconnected is in the chain of every error caused by the connection
	// closing.
	ErrDisconnected = errors.New("cdp: connection closed")

	// ErrSessionDetached is in the chain of every error caused by a target
	// session ending.
	ErrSessionDetached = errors.New("cdp: session detached")

	// ErrPolicyDenied is in the chain of every policy refusal.
	ErrPolicyDenied = errors.New("cdp: call refused by the stealth policy")

	// ErrSubscriberLagged is reported by Subscription.Err when the subscriber
	// did not keep up and its buffer overflowed. The reader never waits for a
	// subscriber, so a slow one is dropped instead.
	ErrSubscriberLagged = errors.New("cdp: subscriber lagged and was dropped")

	// ErrEventOverflow is in the chain of the error that ends a session whose
	// event queue passed its hard cap with events that cannot be shed.
	ErrEventOverflow = errors.New("cdp: session event queue overflowed")

	// ErrMessageTooLarge is returned by a transport when an incoming message
	// exceeds the configured maximum size. The stream cannot be resynchronized
	// after that, so the connection closes.
	ErrMessageTooLarge = errors.New("cdp: message exceeds the maximum size")
)

// ProtocolError is an error the browser returned for a call.
type ProtocolError struct {
	Method  string `json:"-"`
	Code    int64  `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitzero"`
}

// Error implements error.
func (e *ProtocolError) Error() string {
	s := fmt.Sprintf("%s: %s (%d)", e.Method, e.Message, e.Code)
	if e.Data != "" {
		s += ": " + e.Data
	}
	return s
}

func protocolErr(pe *ProtocolError) error {
	return action.Wrap(pe, CodeProtocolError, "the browser rejected "+pe.Method+": "+pe.Message,
		"Check the parameters of the call; the page may have changed since the last observation.")
}

func malformedErr(method string, cause error) error {
	return action.Wrap(cause, CodeProtocolError, "could not decode the reply to "+method,
		"This is a bug in Reya Browser or an unsupported browser version; please report it.")
}

func disconnectedErr(method string, cause error) error {
	msg := "the browser connection is closed"
	if method != "" {
		msg = method + " failed: " + msg
	}
	return action.Wrap(errors.Join(ErrDisconnected, cause), CodeDisconnected, msg,
		"The browser exited or was closed; the session restarts it on the next call if restart is enabled.")
}

func detachedErr(method string, cause error) error {
	msg := "the target is gone"
	if method != "" {
		msg = method + " failed: " + msg
	}
	return action.Wrap(errors.Join(ErrSessionDetached, cause), CodeSessionDetached, msg,
		"The tab, frame or worker closed. List the tabs and pick another one.")
}

func timeoutErr(method string, cause error) error {
	return action.Wrap(cause, CodeTimeout, method+" got no reply in time",
		"The page may be busy or hung. Retry, or reload the tab.")
}

// ctxErr turns the end of a call's context into an error. A deadline becomes
// CodeTimeout; a cancellation stays a plain wrapped context.Canceled because
// the caller asked for it.
func ctxErr(method string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return timeoutErr(method, err)
	}
	return fmt.Errorf("cdp: %s: %w", method, err)
}
