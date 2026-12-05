package events

import (
	"fmt"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Error codes returned by the event bus.
const (
	// CodeLagged means a subscriber did not keep up and was dropped. The error wraps a *LaggedError
	// that says where to resume reading.
	CodeLagged action.Code = "EVENTS_LAGGED"
	// CodeClosed means the bus has been shut down.
	CodeClosed action.Code = "EVENTS_CLOSED"
)

// ErrClosed is returned by subscriptions and Wait once the bus (or the subscription itself) is closed.
var ErrClosed = action.New(CodeClosed, "the event bus is closed",
	"The daemon is shutting down or the subscription was closed; reconnect and read with a cursor.")

// LaggedError is the cause behind a CodeLagged error: the subscriber's channel was full, so it was dropped.
// Every event up to and including Next was either delivered on the channel or did not match the filter.
// Resume with ReadSince(filter, Next, ...) to get the rest without loss or duplicates.
type LaggedError struct {
	Next uint64
}

func (e *LaggedError) Error() string {
	return fmt.Sprintf("subscriber lagged; resume reading after seq %d", e.Next)
}

func lagged(next uint64) error {
	return action.Wrap(&LaggedError{Next: next}, CodeLagged,
		"the event stream fell behind and was closed",
		fmt.Sprintf("Read the missed events with since=%d, then subscribe again.", next))
}
