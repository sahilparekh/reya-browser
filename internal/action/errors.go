// Package action holds the agent-facing action layer. This file defines the shared error type:
// every error returned to an agent carries a stable code, a message and an actionable hint.
package action

import (
	"errors"
	"fmt"
)

// Code is a stable, UPPER_SNAKE error identifier that agents can branch on.
// Packages declare their own codes as typed constants (see each package's codes.go).
type Code string

// Error is the error shape returned to agents.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"` // what the agent should do next
	Err     error  `json:"-"`              // underlying cause, never shown to agents
}

func (e *Error) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("%s: %s (%s)", e.Code, e.Message, e.Hint)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

// New builds an Error.
func New(code Code, message, hint string) *Error {
	return &Error{Code: code, Message: message, Hint: hint}
}

// Wrap builds an Error that keeps cause for errors.Is / errors.As.
func Wrap(cause error, code Code, message, hint string) *Error {
	return &Error{Code: code, Message: message, Hint: hint, Err: cause}
}

// CodeOf returns the code of the first *Error in err's chain, or "" if there is none.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
