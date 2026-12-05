package profile

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// NamePattern is the allowed form of a profile name, after lower-casing.
const NamePattern = `^[a-z0-9][a-z0-9_-]{0,63}$`

// ReservedName cannot be used for a profile: it names the throwaway profile of a session.
const ReservedName = "ephemeral"

var nameRE = regexp.MustCompile(NamePattern)

// NormalizeName lower-cases name and validates it. macOS file systems are normally
// case-insensitive, so "Work" and "work" must be the same profile. Only ASCII is accepted, so a
// name can never contain a path separator, a dot or anything that changes meaning on disk.
func NormalizeName(name string) (string, error) {
	for i := 0; i < len(name); i++ {
		if name[i] >= 0x80 {
			return "", invalidName(name)
		}
	}
	n := strings.ToLower(name)
	// A Windows device name (con, nul, com1 ...) is refused on every OS: the profile's folder is
	// named after it.
	if !nameRE.MatchString(n) || n == ReservedName || winpath.IsDeviceName(n) {
		return "", invalidName(name)
	}
	return n, nil
}

func invalidName(name string) error {
	shown := name
	if len(shown) > 80 {
		shown = shown[:80] + "…"
	}
	msg := fmt.Sprintf("%q is not a valid profile name", shown)
	if strings.ToLower(name) == ReservedName {
		msg = fmt.Sprintf("%q is reserved for throwaway sessions", name)
	}
	return action.New(CodeNameInvalid, msg,
		"Use 1-64 characters: lowercase letters, digits, '_' and '-', starting with a letter or digit (for example \"work\" or \"acme-2\").")
}
