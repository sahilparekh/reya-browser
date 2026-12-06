// Package testpath turns the Unix-style absolute paths of test tables into absolute paths on
// the system the tests run on. It is for tests only.
package testpath

import (
	"path/filepath"
	"runtime"
	"strings"
)

// Abs returns p, a slash-separated absolute path such as "/data/profiles/work", as an absolute
// path here: unchanged on Unix, on drive C: with backslashes on Windows ("C:\data\profiles\work").
func Abs(p string) string {
	if runtime.GOOS != "windows" || !strings.HasPrefix(p, "/") {
		return p
	}
	return `C:` + filepath.FromSlash(p)
}
