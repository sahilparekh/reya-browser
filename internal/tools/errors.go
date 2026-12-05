package tools

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync/atomic"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// InternalErrorHook receives the cause of every INTERNAL error together with the reference id shown
// to the agent, so the service can log the details the agent never sees.
type InternalErrorHook func(ref string, cause error)

var internalHook atomic.Pointer[InternalErrorHook]

// SetInternalErrorHook installs the hook called for INTERNAL errors (nil removes it). Agents only
// see a fixed message and the reference id; the hook gets the real cause.
func SetInternalErrorHook(h InternalErrorHook) {
	if h == nil {
		internalHook.Store(nil)
		return
	}
	internalHook.Store(&h)
}

// ErrorResult converts err into a failed Result. An *action.Error in the chain is used as is;
// context cancellation and deadlines become CANCELLED and TIMEOUT. Anything else becomes INTERNAL
// with a fixed message and a short reference id: raw error text can carry paths, URLs with tokens
// or upstream responses, so it is kept in action.Error.Err and passed to the internal error hook
// instead of being shown.
func ErrorResult(err error) *Result {
	var ae *action.Error
	switch {
	case errors.As(err, &ae):
	case errors.Is(err, context.Canceled):
		ae = action.Wrap(err, CodeCancelled, "the call was cancelled", "")
	case errors.Is(err, context.DeadlineExceeded):
		ae = action.Wrap(err, CodeTimeout, "the call timed out", "retry with a larger timeout_ms")
	default:
		ae = internalError(err)
	}
	return &Result{OK: false, Error: ae}
}

func internalError(cause error) *action.Error {
	ref := newRef()
	if h := internalHook.Load(); h != nil {
		(*h)(ref, cause)
	}
	return action.Wrap(cause, CodeInternal, "internal error; see the service log, ref "+ref,
		"retry once; if it fails again, run `reya-browser doctor`")
}

// newRef returns a short random reference id such as "ab12cd".
func newRef() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
