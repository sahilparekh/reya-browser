package cdp

import (
	"context"
	"fmt"
)

// GrantKind names a capability that lets one restricted call through the
// stealth policy. There is deliberately no kind that grants everything.
type GrantKind uint8

// Grant kinds.
const (
	// GrantMainWorld allows a call that runs in, or hands out objects from,
	// the page's own JavaScript world, where page scripts can observe it.
	// Only the explicit main-world escape hatch (eval with world=main) uses it.
	GrantMainWorld GrantKind = iota + 1

	// GrantFingerprint allows the identity overrides (user agent, timezone,
	// locale, geolocation, screen and device metrics). Only the stealth
	// package uses it, so that the values a page sees stay coherent.
	GrantFingerprint

	// GrantDebug allows calls meant for tests and the dashboard: overlays and
	// deliberate crashes.
	GrantDebug
)

// String returns the kind's stable lower-case name.
func (k GrantKind) String() string {
	switch k {
	case GrantMainWorld:
		return "main_world"
	case GrantFingerprint:
		return "fingerprint"
	case GrantDebug:
		return "debug"
	default:
		return fmt.Sprintf("grant(%d)", uint8(k))
	}
}

// Grant is one capability carried in a call's context, with the reason the
// caller gave for it. The reason is written to the audit log and the log.
type Grant struct {
	Kind   GrantKind
	Reason string
}

type grantKey struct{}

// WithGrant returns a context that carries a grant of kind for the calls made
// with it. reason must say who asked and why (for example "eval tool,
// world=main"); a grant with an empty reason is treated as no grant. Grants
// accumulate: a context can carry several kinds.
func WithGrant(ctx context.Context, kind GrantKind, reason string) context.Context {
	prev := GrantsFrom(ctx)
	next := make([]Grant, len(prev), len(prev)+1)
	copy(next, prev)
	next = append(next, Grant{Kind: kind, Reason: reason})
	return context.WithValue(ctx, grantKey{}, next)
}

// GrantsFrom returns the grants carried by ctx, oldest first. The returned
// slice must not be modified.
func GrantsFrom(ctx context.Context) []Grant {
	g, _ := ctx.Value(grantKey{}).([]Grant)
	return g
}

// grantFor returns the most recent grant of kind in ctx.
func grantFor(ctx context.Context, kind GrantKind) (Grant, bool) {
	gs := GrantsFrom(ctx)
	for i := len(gs) - 1; i >= 0; i-- {
		if gs[i].Kind == kind {
			return gs[i], true
		}
	}
	return Grant{}, false
}

// MarshalText implements encoding.TextMarshaler.
func (k GrantKind) MarshalText() ([]byte, error) { return []byte(k.String()), nil }
