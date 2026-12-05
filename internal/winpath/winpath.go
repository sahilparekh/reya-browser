// Package winpath holds the Windows rules for paths and file names that come from outside the
// operator: an agent, a page, or another process's command line. The checks are pure string
// functions that read both / and \ as separators, so they behave (and are tested) the same on
// every OS; Guard applies them only on Windows, where such a path can name a remote share or a
// device.
package winpath

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
)

// ErrNotLocal is wrapped by every CheckLocal refusal.
var ErrNotLocal = errors.New("not a plain local path")

func isSep(c byte) bool { return c == '/' || c == '\\' }

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// CheckLocal refuses a path that Windows would resolve to anything but a file on a local drive:
//   - a UNC or device path (\\host\share, //host/share, \\?\, \\.\, \??\), which opening, or even
//     stating, sends to a remote host (with the user's NTLM credentials) or a device;
//   - a drive-relative path (C:foo), which depends on the per-drive current directory;
//   - a colon after the drive letter (an NTFS alternate data stream);
//   - a reserved device name (CON, NUL, COM1, LPT¹, CONOUT$ ..., with any extension) in any
//     element;
//   - an element ending in a dot or a space (other than . and ..), which Windows drops, so the
//     name would alias another.
//
// Relative paths without a drive are allowed; callers that need an absolute path check that
// themselves. It touches nothing.
func CheckLocal(p string) error {
	refuse := func(why string) error { return fmt.Errorf("%q %s: %w", p, why, ErrNotLocal) }
	switch {
	case strings.ContainsRune(p, 0):
		return refuse("has a NUL character")
	case len(p) >= 2 && isSep(p[0]) && isSep(p[1]):
		return refuse("is a network (UNC) or device path")
	case len(p) >= 4 && isSep(p[0]) && p[1] == '?' && p[2] == '?' && isSep(p[3]):
		return refuse("is an NT device path")
	}
	rest := p
	if len(p) >= 2 && p[1] == ':' {
		if !isLetter(p[0]) {
			return refuse("has a colon that is not a drive letter")
		}
		if len(p) == 2 || !isSep(p[2]) {
			return refuse("is relative to a drive's current folder")
		}
		rest = p[2:]
	}
	for _, c := range strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
		if c == "." || c == ".." {
			continue
		}
		if strings.ContainsRune(c, ':') {
			return refuse("names an alternate data stream")
		}
		if strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ") {
			return refuse("has an element ending in a dot or a space")
		}
		if IsDeviceName(c) {
			return refuse("names a Windows device (" + c + ")")
		}
	}
	return nil
}

// Guard is CheckLocal on Windows and nil elsewhere.
func Guard(p string) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	return CheckLocal(p)
}

// IsDeviceName reports whether one path element is a Windows reserved device name, with or
// without an extension and trailing spaces: CON, PRN, AUX, NUL, CONIN$, CONOUT$, COM0-9 and
// LPT0-9 (including the superscript digits ¹ ² ³), in any letter case.
func IsDeviceName(c string) bool {
	base, _, _ := strings.Cut(c, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	r := []rune(base)
	return len(r) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) &&
		strings.ContainsRune("0123456789¹²³", r[3])
}

// badNameChars are the characters Windows does not allow in a file name (besides control
// characters and the separators).
const badNameChars = `:<>"|?*`

// NameProblem says what is wrong with one path element on Windows, or "": a colon (an NTFS
// alternate data stream, or a drive), characters Windows does not allow in names, a control
// character, a trailing dot or space (dropped by the file system, so the name would alias
// another), or a device name (CON, NUL, COM1, ...), with or without an extension.
func NameProblem(c string) string {
	switch {
	case strings.ContainsAny(c, badNameChars):
		return "has a character Windows does not allow in a name"
	case strings.ContainsFunc(c, func(r rune) bool { return r < 0x20 }):
		return "has a control character"
	case strings.HasSuffix(c, ".") || strings.HasSuffix(c, " "):
		return "ends with a dot or a space"
	case IsDeviceName(c):
		return "is a Windows device name"
	}
	return ""
}

// SafeComponent rewrites one file name so NameProblem finds nothing wrong with it: characters
// Windows refuses become "_", control characters are dropped, trailing dots and spaces are
// trimmed, and a device name gets a leading "_" (NUL.txt becomes _NUL.txt). The result may be
// empty; separators are not handled (pass one element).
func SafeComponent(c string) string {
	var b strings.Builder
	for _, r := range c {
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case strings.ContainsRune(badNameChars, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimRight(b.String(), ". ")
	if IsDeviceName(out) {
		out = "_" + out
	}
	return out
}
