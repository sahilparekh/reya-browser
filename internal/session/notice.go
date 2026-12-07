package session

// Event and notice types.
const (
	EventCreated      = "session.created"
	EventReady        = "session.ready"
	EventClosed       = "session.closed"
	EventCrashed      = "session.crashed"
	EventLeaseAcquire = "lease.acquired"
	EventLeaseRenew   = "lease.renewed"
	EventLeaseRelease = "lease.released"
	EventLeaseReclaim = "lease.reclaimed"
	// EventPaused: the session was paused for a person (or the operator took a pause over).
	EventPaused = "session.paused"
	// EventResumed: the session's pause ended.
	EventResumed = "session.resumed"
	// EventPauseExpired: a pause outlived hitl.max_pause: an agent's own pause was lifted, any
	// other leaves the session to the idle policy.
	EventPauseExpired = "session.pause_expired"
)

// Reasons in session.closed events.
const (
	ReasonRequested = "requested"
	ReasonIdle      = "idle"
	ReasonEvicted   = "evicted"
	ReasonCrashed   = "crashed"
	ReasonOwnerGone = "owner_gone"
	ReasonStopping  = "daemon_stop"
	ReasonKilled    = "killed"
)

// Notice is something an agent should learn on its next call: a session it got, a lease it lost,
// a session of its that was closed. Transports attach notices to the tool result.
type Notice struct {
	Type    string         `json:"type"`
	Session string         `json:"session,omitempty"`
	Text    string         `json:"text"`
	Data    map[string]any `json:"data,omitempty"`
	// stamp is the clock's count when the notice was queued for its owner (Options.Known).
	stamp uint64
}

// maxPending bounds the notices kept for one owner between its calls.
const maxPending = 32
