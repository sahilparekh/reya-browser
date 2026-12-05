package tabs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// maxNameBytes caps a saved file name, in UTF-8 bytes.
const maxNameBytes = 200

// maxExtBytes is the longest extension kept apart when a name is cut or
// numbered; a longer one counts as part of the name.
const maxExtBytes = 16

// maxCollisions bounds the " (n)" suffixes tried before giving up.
const maxCollisions = 10000

// fallbackName is used when nothing of a suggested name survives.
const fallbackName = "download"

// partialExt is the browser's extension for a download in progress.
const partialExt = ".crdownload"

// SafeName turns a name suggested by a page or a server into a plain file
// name: only the last path element is kept (both / and \ separate), control
// and bidirectional-override characters are removed, leading dots and
// spaces and trailing dots and spaces are trimmed (so the result is never
// hidden and never "." or ".."), and it is cut to 200 UTF-8 bytes keeping
// an extension of up to 16 bytes. A name like the browser's own files (a
// download id, or one ending in .crdownload) gets an underscore so it cannot
// be mistaken for one. Characters Windows does not allow in a name (<>:"|?*) become "_" and a
// Windows device name (CON, NUL.txt, COM1.pdf ...) gets a leading "_", on every OS. Nothing
// left gives "download".
func SafeName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == utf8.RuneError, r < 0x20, r == 0x7f, unicode.Is(unicode.Cc, r):
			continue
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x200e, r == 0x200f, r == 0xfeff:
			continue // bidi overrides and marks can disguise an extension
		case r == ':':
			b.WriteRune('_') // shown as "/" by macOS Finder
		default:
			b.WriteRune(r)
		}
	}
	// Characters and device names Windows refuses are rewritten on every OS: a file saved here
	// may be opened on Windows later.
	name = strings.Trim(winpath.SafeComponent(strings.Trim(b.String(), ". \t")), ". \t")
	if name == "" {
		return fallbackName
	}
	if len(name) > maxNameBytes {
		ext := keptExt(name)
		stem := truncateUTF8(strings.TrimSuffix(name, ext), maxNameBytes-len(ext))
		stem = strings.TrimRight(stem, ". \t")
		if strings.TrimSpace(stem) == "" {
			return fallbackName
		}
		name = stem + ext
	}
	// Names of the browser's own files are changed in place (same length).
	if strings.HasSuffix(strings.ToLower(name), partialExt) {
		name = name[:len(name)-len(partialExt)] + "_" + name[len(name)-len(partialExt)+1:]
	}
	if ext := filepath.Ext(name); isGUID(name) || isGUID(strings.TrimSuffix(name, ext)) {
		name = name[:8] + "_" + name[9:]
	}
	return name
}

// keptExt returns the extension of name that cutting and numbering keep:
// at most maxExtBytes, and never the whole name.
func keptExt(name string) string {
	ext := filepath.Ext(name)
	if len(ext) > maxExtBytes || len(ext) == len(name) || !utf8.ValidString(ext) {
		return ""
	}
	return ext
}

// isGUID reports whether s looks like a browser download id
// (8-4-4-4-12 hexadecimal digits).
func isGUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune. A
// negative n gives "".
func truncateUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// candidate returns the i-th name to try for name: name itself, then
// "stem (1).ext", "stem (2).ext" …, never longer than maxNameBytes.
func candidate(name string, i int) string {
	if i == 0 {
		return name
	}
	ext := keptExt(name)
	suffix := fmt.Sprintf(" (%d)", i)
	stem := truncateUTF8(strings.TrimSuffix(name, ext), maxNameBytes-len(ext)-len(suffix))
	if strings.TrimSpace(stem) == "" {
		stem = fallbackName
	}
	return stem + suffix + ext
}

// ClaimName moves the file src into dir under SafeName(name), adding
// " (n)" before the extension when that name is taken. A name is claimed
// atomically (a hard link, or an exclusive create plus rename where links
// are not supported), so two downloads never overwrite each other or an
// existing file. It returns the final path. src must be inside dir. It never
// panics: a failure of any kind is an error.
func ClaimName(dir, name, src string) (string, error) {
	return claimName(dir, name, src, nil)
}

// claimName is ClaimName that also passes over names skip reports (names
// promised to other files).
func claimName(dir, name, src string, skip func(string) bool) (dst string, err error) {
	defer func() {
		if r := recover(); r != nil {
			dst, err = "", fmt.Errorf("naming %q failed: %v", name, r)
		}
	}()
	name = SafeName(name)
	for i := range maxCollisions {
		c := candidate(name, i)
		if skip != nil && skip(c) {
			continue
		}
		dst := filepath.Join(dir, c)
		if dst == src {
			return dst, nil
		}
		err := os.Link(src, dst)
		if err == nil {
			if err := os.Remove(src); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return dst, err
			}
			return dst, nil
		}
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			return "", err // src is gone
		}
		// No hard links here: claim the name with an exclusive create, then
		// rename over our own placeholder.
		f, cerr := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if cerr != nil {
			if errors.Is(cerr, fs.ErrExist) {
				continue
			}
			return "", cerr
		}
		f.Close()
		if err := os.Rename(src, dst); err != nil {
			os.Remove(dst)
			return "", err
		}
		return dst, nil
	}
	return "", fmt.Errorf("no free file name for %q in %s", name, dir)
}

// freeName returns the first name ClaimName would try for name in dir that
// no file has and skip does not report. It only looks: nothing is created.
func freeName(dir, name string, skip func(string) bool) (free string) {
	defer func() {
		if r := recover(); r != nil {
			free = fallbackName
		}
	}()
	name = SafeName(name)
	for i := range maxCollisions {
		c := candidate(name, i)
		if skip != nil && skip(c) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, c)); errors.Is(err, fs.ErrNotExist) {
			return c
		}
	}
	return name
}

// CreateNamed creates a new file in dir under SafeName(name), with the
// same collision rule as ClaimName, writes data to it and returns its path.
// It never panics.
func CreateNamed(dir, name string, data []byte) (string, error) {
	p, _, err := createFrom(dir, name, strings.NewReader(string(data)), -1)
	return p, err
}

// errTooLarge is returned by createFrom when r holds more than limit bytes.
var errTooLarge = errors.New("too large")

// createFrom creates a new file (mode 0600) in dir under SafeName(name),
// with ClaimName's collision rule, and copies r into it: at most limit
// bytes (negative: no limit), else the file is removed and errTooLarge
// returned. It returns the path and the bytes written.
func createFrom(dir, name string, r io.Reader, limit int64) (dst string, n int64, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			dst, n, err = "", 0, fmt.Errorf("naming %q failed: %v", name, rec)
		}
	}()
	name = SafeName(name)
	for i := range maxCollisions {
		dst := filepath.Join(dir, candidate(name, i))
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", 0, err
		}
		src := r
		if limit >= 0 {
			src = io.LimitReader(r, limit+1)
		}
		n, err := io.Copy(f, src)
		if err == nil && limit >= 0 && n > limit {
			err = errTooLarge
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(dst)
			return "", 0, err
		}
		return dst, n, nil
	}
	return "", 0, fmt.Errorf("no free file name for %q in %s", name, dir)
}
