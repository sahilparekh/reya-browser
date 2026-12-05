package geo

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/sahilparekh/reya-browser/internal/action"
)

// Error codes returned by this package, carried in *action.Error.
const (
	// CodeNoPublicLocation: the address is private, loopback, link-local,
	// shared (CGNAT), documentation or otherwise reserved; it says nothing
	// about where anyone is.
	CodeNoPublicLocation action.Code = "GEO_NO_PUBLIC_LOCATION"
	// CodeNotFound: the database has no country for the address.
	CodeNotFound action.Code = "GEO_NOT_FOUND"
	// CodeUnavailable: no usable copy of the database exists and none could
	// be fetched (offline, never-download mode, a broken mirror).
	CodeUnavailable action.Code = "GEO_DB_UNAVAILABLE"
	// CodeExitIP: the public address could not be learned through the dialer.
	CodeExitIP action.Code = "GEO_EXIT_IP"
)

// Sentinels for errors.Is. Every error this package returns for these cases
// is an *action.Error whose chain also holds the typed error below.
var (
	ErrNoPublicLocation = errors.New("geo: address has no public location")
	ErrNotFound         = errors.New("geo: address not found in the database")
	ErrUnavailable      = errors.New("geo: database unavailable")
	ErrExitIP           = errors.New("geo: exit address unknown")
)

// NoPublicLocationError reports an address in a non-public range.
type NoPublicLocationError struct {
	IP     netip.Addr
	Prefix netip.Prefix // the reserved range it falls in
	Reason string       // "private", "loopback", "shared address space (CGNAT)", ...
}

func (e *NoPublicLocationError) Error() string {
	return fmt.Sprintf("geo: %s is a %s address (%s) and has no public location", e.IP, e.Reason, e.Prefix)
}

// Is makes errors.Is(err, ErrNoPublicLocation) true.
func (e *NoPublicLocationError) Is(target error) bool { return target == ErrNoPublicLocation }

// NotFoundError reports a public address the database has no country for,
// or a country the built-in table has no time zone and language for.
type NotFoundError struct {
	IP      netip.Addr
	Country string // set when the database knew the country but the table does not
	Release string
}

func (e *NotFoundError) Error() string {
	if e.Country != "" {
		return fmt.Sprintf("geo: %s is in %s, which has no time zone or language data", e.IP, e.Country)
	}
	return fmt.Sprintf("geo: %s is not in the IP database (release %s)", e.IP, e.Release)
}

// Is makes errors.Is(err, ErrNotFound) true.
func (e *NotFoundError) Is(target error) bool { return target == ErrNotFound }

func noPublicLocation(e *NoPublicLocationError) error {
	return action.Wrap(e, CodeNoPublicLocation, e.Error()[len("geo: "):],
		"Look up the public exit address of the session (through its proxy), not a local one.")
}

func notFound(e *NotFoundError) error {
	return action.Wrap(e, CodeNotFound, e.Error()[len("geo: "):],
		"Give the location explicitly (country, time zone and locale).")
}

func unavailable(msg string, cause error) error {
	if cause == nil {
		cause = ErrUnavailable
	} else {
		cause = errors.Join(ErrUnavailable, cause)
	}
	return action.Wrap(cause, CodeUnavailable, msg,
		"Allow the IP database download, point the database URL at a reachable mirror or local file, or give the location explicitly.")
}
