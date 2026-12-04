package vault

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
	"unicode/utf8"
)

// Plain is a resolved secret value, released for one use. It never prints, logs or
// marshals its value: every formatting path yields "[secret:NAME]". Read the value
// only through WithValue, and call Wipe as soon as it has been used.
type Plain struct {
	name  string
	kind  Kind
	field string // "username" / "password" for a basic_auth part, else ""
	b     []byte
}

// Name returns the secret's name.
func (p *Plain) Name() string { return p.name }

// Kind returns the secret's kind.
func (p *Plain) Kind() Kind { return p.kind }

// Field returns "username" or "password" for a part of a basic_auth secret, else "".
func (p *Plain) Field() string { return p.field }

// Len returns the value's length in bytes (0 after Wipe).
func (p *Plain) Len() int { return len(p.b) }

// RuneLen returns the value's length in characters.
func (p *Plain) RuneLen() int { return utf8.RuneCount(p.b) }

// WithValue calls fn with the value. fn must not retain the slice or copy it
// anywhere that outlives the call (logs, errors, results).
func (p *Plain) WithValue(fn func(value []byte) error) error {
	if p.b == nil {
		return newErr(CodeUnknown, "the secret value was already wiped")
	}
	return fn(p.b)
}

// Equal reports, in constant time for equal lengths, whether the value equals b.
// It lets callers verify what a page holds without exposing the value.
func (p *Plain) Equal(b []byte) bool {
	return len(b) == len(p.b) && subtle.ConstantTimeCompare(p.b, b) == 1
}

// Digest returns SHA-256 of the value, for in-process comparisons (never return or log it:
// a digest of a low-entropy secret can be brute-forced).
func (p *Plain) Digest() [32]byte { return sha256.Sum256(p.b) }

// Wipe zeroes the value. Safe to call more than once.
func (p *Plain) Wipe() {
	if p == nil {
		return
	}
	wipe(p.b)
	p.b = nil
}

// The redacting methods below have value receivers so that formatting a Plain by
// value (*p) is redacted too, not just formatting the pointer.

func (p Plain) redacted() string {
	if p.field != "" {
		return Marker(p.name + "." + p.field)
	}
	return Marker(p.name)
}

// String implements fmt.Stringer without the value.
func (p Plain) String() string { return p.redacted() }

// GoString implements fmt.GoStringer without the value.
func (p Plain) GoString() string { return "vault.Plain{" + p.redacted() + "}" }

// Format implements fmt.Formatter so every verb prints the redacted form.
func (p Plain) Format(f fmt.State, _ rune) { io.WriteString(f, p.redacted()) }

// MarshalJSON encodes the redacted form.
func (p Plain) MarshalJSON() ([]byte, error) { return []byte(`"` + p.redacted() + `"`), nil }

// MarshalText encodes the redacted form.
func (p Plain) MarshalText() ([]byte, error) { return []byte(p.redacted()), nil }

// LogValue implements slog.LogValuer with the redacted form.
func (p Plain) LogValue() slog.Value { return slog.StringValue(p.redacted()) }

// BasicAuth splits a basic_auth value into its username and password parts. The
// receiver is left untouched; the caller wipes all three.
func (p *Plain) BasicAuth() (user, pass *Plain, err error) {
	if p.kind != KindBasicAuth {
		return nil, nil, refuse(CodeKindMismatch, p.name+" is not a basic_auth secret")
	}
	u, pw, err := splitBasicAuth(p.b)
	if err != nil {
		return nil, nil, refuse(CodeCorrupt, p.name+" does not hold a valid username and password")
	}
	return &Plain{name: p.name, kind: p.kind, field: "username", b: u},
		&Plain{name: p.name, kind: p.kind, field: "password", b: pw}, nil
}
