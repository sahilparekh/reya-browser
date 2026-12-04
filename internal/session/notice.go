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
}

// maxPending bounds the notices kept for one owner between its calls.
const maxPending = 32
