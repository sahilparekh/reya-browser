package vault

import (
	"strings"
)

// MaxNameLen is the longest secret name.
const MaxNameLen = 64

// Kind is the kind of a secret. It decides how the secret may be used.
type Kind string

// Secret kinds.
const (
	KindPassword  Kind = "password"   // typed; masked in screenshots
	KindUsername  Kind = "username"   // typed
	KindAPIKey    Kind = "api_key"    // typed
	KindTOTPSeed  Kind = "totp_seed"  // otpauth:// URL; only codes are typed
	KindBasicAuth Kind = "basic_auth" // {"username","password"}; HTTP auth or .username/.password
	KindNote      Kind = "note"       // never typed; masking only
)

// Kinds lists every kind.
var Kinds = []Kind{KindPassword, KindUsername, KindAPIKey, KindTOTPSeed, KindBasicAuth, KindNote}

// Valid reports whether k is a known kind.
func (k Kind) Valid() bool {
	switch k {
	case KindPassword, KindUsername, KindAPIKey, KindTOTPSeed, KindBasicAuth, KindNote:
		return true
	}
	return false
}

// NeedsDomains reports whether a secret of this kind must name its allowed domains
// (or opt in to any domain explicitly).
func (k Kind) NeedsDomains() bool {
	switch k {
	case KindPassword, KindUsername, KindTOTPSeed, KindBasicAuth:
		return true
	}
	return false
}

// ParseKind parses a kind name; "" yields KindPassword.
func ParseKind(s string) (Kind, error) {
	if s == "" {
		return KindPassword, nil
	}
	k := Kind(strings.ToLower(strings.TrimSpace(s)))
	if !k.Valid() {
		return "", newErr(CodeValueInvalid, "unknown secret kind")
	}
	return k, nil
}

// ValidName reports whether s is a canonical secret name: ^[A-Z][A-Z0-9_]{1,63}$.
func ValidName(s string) bool {
	if len(s) < 2 || len(s) > MaxNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '_'):
		default:
			return false
		}
	}
	return true
}

// NormalizeName turns free-form input such as "acme password" or "acme-password"
// into the canonical UPPER_SNAKE name ACME_PASSWORD. Letters are upper-cased, runs of
// spaces, dashes, dots, slashes and underscores become one underscore, and leading or
// trailing separators are dropped. Any other character makes the name invalid.
// The error message never echoes the input.
func NormalizeName(s string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	pendingSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
			fallthrough
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			if pendingSep && b.Len() > 0 {
				b.WriteByte('_')
			}
			pendingSep = false
			b.WriteByte(c)
		case c == ' ' || c == '\t' || c == '-' || c == '.' || c == '/' || c == '_':
			pendingSep = true
		default:
			return "", newErr(CodeNameInvalid, "invalid secret name")
		}
		if b.Len() > MaxNameLen {
			return "", newErr(CodeNameInvalid, "secret name is longer than 64 characters")
		}
	}
	name := b.String()
	if !ValidName(name) {
		return "", newErr(CodeNameInvalid, "invalid secret name")
	}
	return name, nil
}

// placeholderName validates the name inside a placeholder tag: [A-Za-z][A-Za-z0-9_]{1,63},
// returned upper-cased. Placeholder names are not normalized beyond case, so
// "<secret>bad name</secret>" is invalid rather than silently becoming BAD_NAME.
func placeholderName(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 { // strings.ToUpper would fold some non-ASCII letters into ASCII
			return "", false
		}
	}
	name := strings.ToUpper(s)
	if !ValidName(name) {
		return "", false
	}
	return name, true
}
