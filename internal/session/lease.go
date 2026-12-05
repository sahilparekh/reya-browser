package session

import (
	"fmt"
	"sync"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// ConnRef is a transport connection (an MCP session, a WebSocket) a caller speaks through. A
// closed connection means its owner is gone at once.
type ConnRef interface {
	// Alive reports whether the connection is still open.
	Alive() bool
	// Done is closed when the connection closes.
	Done() <-chan struct{}
}

// Conn is a ConnRef for transports: create one per connection and Close it when the
// connection ends.
type Conn struct {
	once sync.Once
	done chan struct{}
}

// NewConn returns an open connection handle.
func NewConn() *Conn { return &Conn{done: make(chan struct{})} }

// Close marks the connection closed. It is safe to call more than once.
func (c *Conn) Close() { c.once.Do(func() { close(c.done) }) }

// Alive implements ConnRef.
func (c *Conn) Alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// Done implements ConnRef.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Caller identifies who makes a call.
type Caller struct {
	// Owner is the lease owner id: "mcp:<client>:<pid>:<conn>", "cli:<pid>", "api:<token-id>",
	// or one the caller chose. Calls with the same Owner are the same agent.
	Owner string
	// PID, when set, is the caller's process on this host; its death ends the caller's leases.
	PID int
	// Conn, when set, is the caller's connection; its closing ends the caller's leases.
	Conn ConnRef
	// Human marks an operator (CLI --force, the dashboard): it may release or close sessions
	// leased to a live owner.
	Human bool
	// Tenant, when set, is the API key the caller signed in with: it finds, lists and uses
	// only sessions made under the same tenant (see tenant.go). Callers on this machine have
	// none; a Human caller sees every session.
	Tenant string
	// Limits, when set, bound what the caller may open.
	Limits *Limits
}

func (c Caller) validate() error {
	if c.Owner == "" {
		return action.New(CodeConfigInvalid, "the caller has no owner id", "This is a bug in the transport: every call must carry an owner.")
	}
	return nil
}

// How an owner is known to be alive, or why it is not.
const (
	ViaConnection = "connection"
	ViaPID        = "pid"
	ViaTTL        = "ttl"
	ViaPaused     = "paused"

	WhyConnClosed = "conn_closed"
	WhyPIDDead    = "pid_dead"
	WhyTTL        = "ttl"
)

// Lease says who drives a session.
type Lease struct {
	Owner      string
	PID        int
	Conn       ConnRef
	AcquiredAt time.Time
	ExpiresAt  time.Time
	TTL        time.Duration

	// gone is closed when this lease ends (released, reclaimed, or the session closed).
	gone chan struct{}
	// frozen is the TTL left when a pause began; the TTL does not run while paused.
	frozen time.Duration
}

func newLease(c Caller, ttl time.Duration, now time.Time) *Lease {
	return &Lease{
		Owner: c.Owner, PID: c.PID, Conn: c.Conn, AcquiredAt: now, ExpiresAt: now.Add(ttl), TTL: ttl,
		gone: make(chan struct{}),
	}
}

func (l *Lease) end() {
	select {
	case <-l.gone:
	default:
		close(l.gone)
	}
}

// MaxLeaseTTL caps every lease time, from a config, a renewal or the manager's options: a
// lease that outlives its owner's interest keeps a browser from being reaped or evicted.
const MaxLeaseTTL = 2 * time.Hour

// LeaseInfo describes a lease for agents.
type LeaseInfo struct {
	Owner      string    `json:"owner"`
	AcquiredAt time.Time `json:"acquired_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	OwnerAlive bool      `json:"owner_alive"`
	// Via says how the owner is known to be alive (connection, pid, ttl, paused), or why it is
	// not (conn_closed, pid_dead, ttl).
	Via string `json:"via"`
	// Note explains an adjustment, such as a lease time capped at MaxLeaseTTL.
	Note string `json:"note,omitempty"`
}

// liveness decides whether a lease's owner is alive. A definitive sign of death (the
// connection closed, the pid gone) wins over the TTL; a live connection or pid keeps the lease
// whatever the TTL says; otherwise the TTL decides (frozen while the session is paused).
func liveness(l *Lease, now time.Time, paused bool, pidAlive func(int) bool) (alive bool, how string) {
	if l.Conn != nil && !l.Conn.Alive() {
		return false, WhyConnClosed
	}
	if l.PID > 0 && !pidAlive(l.PID) {
		return false, WhyPIDDead
	}
	if l.Conn != nil {
		return true, ViaConnection
	}
	if l.PID > 0 {
		return true, ViaPID
	}
	if paused {
		return true, ViaPaused
	}
	if now.Before(l.ExpiresAt) {
		return true, ViaTTL
	}
	return false, WhyTTL
}

// defaultPIDAlive reports whether pid runs on this host (a zombie counts as dead).
func defaultPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := proc.Info(pid)
	if proc.IsNotFound(err) {
		return false
	}
	if err != nil {
		return true // cannot tell: err on the side of the owner
	}
	return !p.Zombie
}

// leasedError builds SESSION_LEASED for a caller that is not the owner.
func leasedError(label string, l *Lease, how string, idle time.Duration, url string, forceHint bool) error {
	msg := fmt.Sprintf("session %q is leased to %s (alive via %s, last call %s ago", label, l.Owner, how, roundDur(idle))
	if url != "" {
		msg += ", at " + clip(url, 200)
	}
	msg += ")"
	// A person ends another owner's live lease by force-closing the session with the operator
	// token (DELETE /v1/sessions/{name}?force=true); there is no CLI command for it.
	forceClose := "DELETE /v1/sessions/" + label + "?force=true"
	hint := fmt.Sprintf(`Create your own: session(action="create", profile=…) — or ask a human to close it with the operator token (%s).`, forceClose)
	if forceHint {
		hint = fmt.Sprintf(`Only a human can take a live session from its owner: ask a human to close it with the operator token (%s).`, forceClose)
	}
	return action.New(CodeLeased, msg, hint)
}

func roundDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.Round(time.Second).String()
}
