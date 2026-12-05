// Package cluster lets one reya-browser service (the front) place sessions on other
// reya-browser services (nodes) and route every call about a session to the node that runs it.
//
// A node is an ordinary background service reachable over HTTPS, with an API key made for the
// front (`reya-browser key create NAME --front` on the node). The front keeps the nodes in
// nodes.json in its data directory (`reya-browser node …`), asks each one periodically for its
// health, its capacity and the sessions it holds for the front, and from that keeps a routing
// table of session → node. Nothing about a session moves: its browser, profile, vault, action
// log, recordings and downloads stay on its node, and a session whose node is down is reported
// unreachable, never recreated elsewhere.
//
// Tenancy. The front authenticates its own callers and applies its own API keys' tool, profile,
// secret and session limits before anything is forwarded. Every forwarded request carries the
// caller's tenant label in the Reya-Tenant header ("local" for the front's own machine, else the
// front key id of the caller); the node accepts the header from a front key only and keeps each
// label's sessions apart, in a namespace of the front key's own.
//
// Secrets never pass through the front: placeholders are forwarded as written and resolved on
// the node from the node's vault, and nothing the front logs or returns holds a value.
package cluster

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// TenantHeader names the front-side tenant a front key acts for on a node.
const TenantHeader = "Reya-Tenant"

// FrontHeader carries the front's own stable id (made once, kept in its data directory). A node
// lets one front at a time use a front key: one key per front.
const FrontHeader = "Reya-Front"

var frontIDRE = regexp.MustCompile(`^[a-f0-9]{32}$`)

// ValidFrontID reports whether s is a front id as fronts make them.
func ValidFrontID(s string) bool { return frontIDRE.MatchString(s) }

// Clean makes a string a node sent safe to print and log: control characters (C0, C1, DEL,
// escape sequences) and bidirectional overrides become '?', invalid UTF-8 is replaced, and it
// is cut to max runes.
func Clean(s string, max int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "?")
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= max {
			b.WriteString("…")
			break
		}
		switch {
		case r < 0x20, r == 0x7f, r >= 0x80 && r < 0xa0,
			r == 0x061c, r == 0x200e, r == 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			r = '?'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// LocalLabel is the tenant label of the front's own machine (its agent token, its MCP processes).
const LocalLabel = "local"

// Error codes of a front.
const (
	// CodeNoNodeAvailable: no node can take a new session now (all draining, none matches what
	// was asked, all unreachable or full); the message says which.
	CodeNoNodeAvailable action.Code = "NO_NODE_AVAILABLE"
	// CodeNodeUnreachable: the node that runs the session does not answer. The session is not
	// recreated elsewhere: its state lives in that browser.
	CodeNodeUnreachable action.Code = "NODE_UNREACHABLE"
	// CodeTenantNotAllowed: a request named a tenant without a front key, or a front key's
	// request named none or an invalid one.
	CodeTenantNotAllowed action.Code = "TENANT_NOT_ALLOWED"
	// CodeFrontKeyInUse: a front key was used by a second front while another uses it (one key
	// per front), or by a service that is itself a front (fronts do not chain).
	CodeFrontKeyInUse action.Code = "FRONT_KEY_IN_USE"
	// CodeSessionOnNode: an operator route of the front was asked about a session that runs on a
	// node; the operator acts on it on that node.
	CodeSessionOnNode action.Code = "SESSION_ON_NODE"
)

var labelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidLabel reports whether s is a tenant label a node accepts: 1-64 characters of a-z, 0-9,
// '_' and '-', starting with a letter or digit.
func ValidLabel(s string) bool { return labelRE.MatchString(s) }

// NodeTenant is the session tenant a node uses for a front key's label: the key's id, a slash
// and the label. Tenants of ordinary keys are bare key ids and the node's own machine has none,
// so no other caller's tenant can equal it.
func NodeTenant(keyID, label string) string { return keyID + "/" + label }

// NodeInfo is what a node tells a front about itself, in GET /v1/auth answered to a front key:
// what placement and health need, and the sessions it holds for the key's tenants (which the
// front's routing table is rebuilt from). It holds no secret.
type NodeInfo struct {
	// Instance changes every time the node's service starts: a new value means the node
	// restarted and every session it held for the front is gone.
	Instance string `json:"instance"`
	Version  string `json:"version"`
	// Sessions and Limit are the node's running sessions (of every caller) and sessions.max.
	Sessions int `json:"sessions"`
	Limit    int `json:"limit"`
	// HeadlessDefault is what a session gets when it asks for neither; Headed says whether it
	// can run a session with a window at all (a display, or a virtual one).
	HeadlessDefault bool `json:"headless_default"`
	Headed          bool `json:"headed"`
	// Profiles are the persistent profiles on the node that the front key may open.
	Profiles []string `json:"profiles"`
	// Held are the sessions of the front key's tenants.
	Held []HeldSession `json:"held"`
}

// HeldSession is one session a node runs for a front.
type HeldSession struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Label    string `json:"label"`
	State    string `json:"state"`
	Headless bool   `json:"headless"`
	Profile  string `json:"profile,omitempty"`
	// Paused is the reason of the session's pause while a person has it.
	Paused string `json:"paused,omitempty"`
	// WaitingSecret is set while an agent's request for a secret waits for the node's operator.
	WaitingSecret bool `json:"waiting_secret,omitempty"`
}
