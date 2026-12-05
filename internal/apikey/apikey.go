// Package apikey keeps the named API keys an operator gives to agents that reach the service
// from other machines.
//
// A key is "rbk_" + a 16-character hex id + "_" + 32 random bytes in base64url (64 characters in
// all). The id is public: it names the key in lists, logs, the action log and metrics. The whole
// key is shown once, when it is made, and only its SHA-256 digest is stored. A key that is
// presented is looked up by its id and its digest compared in constant time; an unknown id is
// compared against a fixed digest, so an answer never tells whether an id exists.
//
// The store is a JSON file in the private data directory (mode 0600). Commands change it under
// a file lock and replace it atomically; the running service only reads it, and reads it again
// as soon as it changes, so a revocation counts from the next request.
package apikey

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sahilparekh/reya-browser/internal/profile"
	"github.com/sahilparekh/reya-browser/internal/vault"
)

// Prefix starts every key.
const Prefix = "rbk_"

// Sizes of a key's parts.
const (
	idBytes     = 8
	secretBytes = 32
	idLen       = 2 * idBytes
	secretLen   = 43 // base64url of 32 bytes, without padding
	// KeyLen is the length of a whole key.
	KeyLen = len(Prefix) + idLen + 1 + secretLen
)

// Limits of the store.
const (
	// MaxActive bounds the keys that are neither revoked nor expired. It also bounds the
	// cardinality of the per-key metrics.
	MaxActive = 256
	// maxRecords bounds the records kept, revoked and expired ones included; the oldest of
	// those are dropped first.
	maxRecords = 1024
	// MaxRate bounds a key's requests per minute.
	MaxRate = 100000
	// maxListed bounds each restriction list.
	maxListed = 64
)

// RoleAgent is the only role a key can have: it drives browsers like the agent token. Operator
// access (secrets, takeover, the dashboard, webhooks, recordings, metrics, keys) stays with the
// operator token.
const RoleAgent = "agent"

// FileName is the store's file in the data directory.
const FileName = "api-keys.json"

// Statuses of a key.
const (
	StatusActive  = "active"
	StatusExpired = "expired"
	StatusRevoked = "revoked"
)

// Restrictions narrow what a key may do. The zero value allows every tool the service serves,
// any number of sessions, no persistent profile and the service's default request rate.
type Restrictions struct {
	// CIDRs are the client addresses the key is accepted from; empty accepts any. A request
	// on the Unix socket counts as coming from loopback.
	CIDRs []string `json:"cidrs,omitempty"`
	// Tools are the tools the key may call, within the service's own tool filter; empty
	// allows them all.
	Tools []string `json:"tools,omitempty"`
	// MaxSessions bounds the key's sessions open at once; 0 means the per-key default (half the
	// service's limit, at least one).
	MaxSessions int `json:"max_sessions,omitempty"`
	// Profiles are the persistent profiles the key may open or manage; "*" allows any. Empty
	// allows throwaway sessions only.
	Profiles []string `json:"profiles,omitempty"`
	// Rate is the key's request budget per minute; 0 means the service's default.
	Rate int `json:"rate_per_min,omitempty"`
	// MaxClients and MaxStreams bound the key's API clients and open event streams; 0 means the
	// service's per-key default.
	MaxClients int `json:"max_clients,omitempty"`
	MaxStreams int `json:"max_streams,omitempty"`
	// Secrets are the vault (and handed-over) secret names the key may see and use, canonical
	// (UPPER_SNAKE); empty allows every secret, as for the agent token.
	Secrets []string `json:"secrets,omitempty"`
	// Front marks the key of a front: another reya-browser service that places sessions here
	// for its own agents. Every request with it names, in the Reya-Tenant header, which of the
	// front's tenants it acts for; sessions are kept apart per tenant, in a namespace of the
	// key's own that no other key's tenant can share. It is an agent key like any other: no
	// operator route, no key management.
	Front bool `json:"front,omitempty"`
}

// Key is one stored key. Hash is the hex SHA-256 of the whole key; it is cleared when the key
// is revoked.
type Key struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Role       string       `json:"role"`
	Hash       string       `json:"hash,omitempty"`
	Created    time.Time    `json:"created"`
	Expires    *time.Time   `json:"expires,omitempty"`
	Revoked    *time.Time   `json:"revoked,omitempty"`
	Rotated    *time.Time   `json:"rotated,omitempty"`
	Generation int          `json:"generation"`
	Restrict   Restrictions `json:"restrict"`

	digest [sha256.Size]byte // decoded Hash
}

// Status is the key's status at now.
func (k Key) Status(now time.Time) string {
	switch {
	case k.Revoked != nil:
		return StatusRevoked
	case k.Expires != nil && !now.Before(*k.Expires):
		return StatusExpired
	}
	return StatusActive
}

// Info describes a key without its digest: what lists, events and the key's holder see.
type Info struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Role       string       `json:"role"`
	Status     string       `json:"status"`
	Created    time.Time    `json:"created"`
	Expires    *time.Time   `json:"expires,omitempty"`
	Revoked    *time.Time   `json:"revoked,omitempty"`
	Rotated    *time.Time   `json:"rotated,omitempty"`
	Generation int          `json:"generation"`
	Restrict   Restrictions `json:"restrict"`
}

// Info describes k at now.
func (k Key) Info(now time.Time) Info {
	return Info{ID: k.ID, Name: k.Name, Role: k.Role, Status: k.Status(now), Created: k.Created, Expires: k.Expires,
		Revoked: k.Revoked, Rotated: k.Rotated, Generation: k.Generation, Restrict: k.Restrict.clone()}
}

func (r Restrictions) clone() Restrictions {
	r.CIDRs, r.Tools, r.Profiles = slices.Clone(r.CIDRs), slices.Clone(r.Tools), slices.Clone(r.Profiles)
	r.Secrets = slices.Clone(r.Secrets)
	return r
}

// AllowsSecret reports whether the key may see and use the secret name (canonical).
func (r Restrictions) AllowsSecret(name string) bool {
	return len(r.Secrets) == 0 || slices.Contains(r.Secrets, name)
}

// AllowsAddr reports whether a request from addr may use the key. An invalid addr (none known)
// is accepted only when the key names no networks.
func (r Restrictions) AllowsAddr(addr netip.Addr) bool {
	if len(r.CIDRs) == 0 {
		return true
	}
	addr = addr.Unmap()
	for _, c := range r.CIDRs {
		if p, err := netip.ParsePrefix(c); err == nil && addr.IsValid() && p.Contains(addr) {
			return true
		}
	}
	return false
}

// AnyProfile reports whether the key may open every persistent profile.
func (r Restrictions) AnyProfile() bool { return slices.Contains(r.Profiles, "*") }

// AllowsProfile reports whether the key may open or manage the persistent profile name.
func (r Restrictions) AllowsProfile(name string) bool {
	if r.AnyProfile() {
		return true
	}
	n, err := profile.NormalizeName(name)
	return err == nil && slices.Contains(r.Profiles, n)
}

// Generate makes a new key: its id and the whole key, which is shown once and never stored.
func Generate() (id, key string, err error) {
	var ib [idBytes]byte
	var sb [secretBytes]byte
	if _, err := rand.Read(ib[:]); err != nil {
		return "", "", fmt.Errorf("apikey: %w", err)
	}
	if _, err := rand.Read(sb[:]); err != nil {
		return "", "", fmt.Errorf("apikey: %w", err)
	}
	id = hex.EncodeToString(ib[:])
	key = Prefix + id + "_" + base64.RawURLEncoding.EncodeToString(sb[:])
	clear(sb[:])
	return id, key, nil
}

// Looks reports whether tok has the shape of a key (it says nothing of whether it is valid).
func Looks(tok string) bool { return strings.HasPrefix(tok, Prefix) }

// parse returns the id of a well-formed key.
func parse(tok string) (string, bool) {
	if len(tok) != KeyLen || !strings.HasPrefix(tok, Prefix) {
		return "", false
	}
	id := tok[len(Prefix) : len(Prefix)+idLen]
	if tok[len(Prefix)+idLen] != '_' || !isHexLower(id) {
		return "", false
	}
	secret := tok[len(Prefix)+idLen+1:]
	if b, err := base64.RawURLEncoding.DecodeString(secret); err != nil || len(b) != secretBytes {
		return "", false
	}
	return id, true
}

// IDOf returns the id part of a well-formed key, for messages to the operator; "" otherwise.
func IDOf(tok string) string {
	id, _ := parse(tok)
	return id
}

func isHexLower(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func digestOf(key string) [sha256.Size]byte { return sha256.Sum256([]byte(key)) }

// dummy is compared against when a presented key's id is unknown, so that path takes the same
// work as a known id with a wrong secret.
var dummy = sha256.Sum256([]byte("reya-browser api key placeholder"))

// Failure says why a presented key was refused. It is for the operator (logs, events, metrics);
// the client is told only that the credential is not valid.
type Failure string

// Reasons a key is refused.
const (
	FailMalformed Failure = "malformed"
	FailUnknown   Failure = "unknown"
	FailMismatch  Failure = "mismatch"
	FailRevoked   Failure = "revoked"
	FailExpired   Failure = "expired"
	FailStore     Failure = "store_unreadable"
)

// check compares the presented key with k (nil when the id is unknown) in constant time.
func check(tok string, k *Key, now time.Time) Failure {
	id, ok := parse(tok)
	sum := digestOf(tok)
	want := dummy
	if k != nil && k.Hash != "" {
		want = k.digest
	}
	match := subtle.ConstantTimeCompare(sum[:], want[:]) == 1
	switch {
	case !ok:
		return FailMalformed
	case k == nil || k.ID != id:
		return FailUnknown
	case k.Revoked != nil:
		return FailRevoked
	case !match:
		return FailMismatch
	case k.Status(now) == StatusExpired:
		return FailExpired
	}
	return ""
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Spec is what a new key is made from.
type Spec struct {
	Name     string
	Role     string // "" means agent
	Expires  *time.Time
	Restrict Restrictions
	// KnownTool, when set, reports whether a tool name exists; unknown names are refused.
	KnownTool func(string) bool
}

// normalize checks and canonicalizes a spec at now.
func (sp *Spec) normalize(now time.Time) error {
	sp.Name = strings.ToLower(strings.TrimSpace(sp.Name))
	if !nameRE.MatchString(sp.Name) {
		return fmt.Errorf("apikey: the name %q must be 1-63 characters of a-z, 0-9, '.', '_' or '-', starting with a letter or digit", clip(sp.Name))
	}
	switch sp.Role {
	case "", RoleAgent:
		sp.Role = RoleAgent
	case "operator":
		return errors.New("apikey: keys cannot have the operator role: operator access stays with the operator token (see server.operator_remote)")
	default:
		return fmt.Errorf("apikey: unknown role %q (keys have the agent role)", clip(sp.Role))
	}
	if sp.Expires != nil {
		t := sp.Expires.UTC().Truncate(time.Second)
		if !t.After(now) {
			return errors.New("apikey: the expiry is not in the future")
		}
		sp.Expires = &t
	}
	r, err := sp.Restrict.normalize(sp.KnownTool)
	if err != nil {
		return err
	}
	sp.Restrict = r
	return nil
}

func (r Restrictions) normalize(known func(string) bool) (Restrictions, error) {
	out := Restrictions{MaxSessions: r.MaxSessions, Rate: r.Rate, MaxClients: r.MaxClients, MaxStreams: r.MaxStreams,
		Front: r.Front}
	if len(r.CIDRs) > maxListed || len(r.Tools) > maxListed || len(r.Profiles) > maxListed || len(r.Secrets) > maxListed {
		return out, fmt.Errorf("apikey: a restriction lists more than %d entries", maxListed)
	}
	for _, c := range r.CIDRs {
		c = strings.TrimSpace(c)
		var p netip.Prefix
		if strings.Contains(c, "/") {
			pp, err := netip.ParsePrefix(c)
			if err != nil {
				return out, fmt.Errorf("apikey: %q is not an address or a network (CIDR)", clip(c))
			}
			p = pp.Masked()
		} else {
			a, err := netip.ParseAddr(c)
			if err != nil {
				return out, fmt.Errorf("apikey: %q is not an address or a network (CIDR)", clip(c))
			}
			p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
		}
		if s := p.String(); !slices.Contains(out.CIDRs, s) {
			out.CIDRs = append(out.CIDRs, s)
		}
	}
	for _, t := range r.Tools {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		if known != nil && !known(t) {
			return out, fmt.Errorf("apikey: there is no tool %q", clip(t))
		}
		if !slices.Contains(out.Tools, t) {
			out.Tools = append(out.Tools, t)
		}
	}
	for _, p := range r.Profiles {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p != "*" {
			n, err := profile.NormalizeName(p)
			if err != nil {
				return out, fmt.Errorf("apikey: %q is not a profile name", clip(p))
			}
			p = n
		}
		if !slices.Contains(out.Profiles, p) {
			out.Profiles = append(out.Profiles, p)
		}
	}
	if slices.Contains(out.Profiles, "*") {
		out.Profiles = []string{"*"}
	}
	for _, n := range r.Secrets {
		if n = strings.TrimSpace(n); n == "" {
			continue
		}
		c, err := vault.NormalizeName(n)
		if err != nil {
			return out, fmt.Errorf("apikey: %q is not a secret name", clip(n))
		}
		if !slices.Contains(out.Secrets, c) {
			out.Secrets = append(out.Secrets, c)
		}
	}
	if out.MaxSessions < 0 || out.MaxSessions > 1000 {
		return out, errors.New("apikey: max sessions must be between 0 (the per-key default) and 1000")
	}
	if out.MaxClients < 0 || out.MaxClients > 1000 || out.MaxStreams < 0 || out.MaxStreams > 1000 {
		return out, errors.New("apikey: max clients and max streams must be between 0 (the per-key default) and 1000")
	}
	if out.Rate < 0 || out.Rate > MaxRate {
		return out, fmt.Errorf("apikey: the rate must be between 0 (the service's default) and %d requests per minute", MaxRate)
	}
	slices.Sort(out.Tools)
	slices.Sort(out.Profiles)
	slices.Sort(out.Secrets)
	return out, nil
}

func clip(s string) string {
	if r := []rune(s); len(r) > 40 {
		return string(r[:40]) + "…"
	}
	return s
}
