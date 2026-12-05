package osperm

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CreatePrivate creates path, which must not exist yet, for reading and writing, private to
// the current user from the moment it exists: mode 0600 on Unix, the private access list
// (see PrivateACL) given to CreateFile on Windows. Nothing written to it was ever readable by
// another user.
func CreatePrivate(path string) (*os.File, error) {
	return OpenFilePrivate(path, os.O_RDWR|os.O_CREATE|os.O_EXCL)
}

// OpenAppendPrivate opens path for appending, creating it private (as CreatePrivate) when it
// does not exist. A final symbolic link (or other reparse point on Windows) is refused with an
// error matching syscall.ELOOP. An existing file keeps its permissions: callers check them.
func OpenAppendPrivate(path string) (*os.File, error) {
	return OpenFilePrivate(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND)
}

// CreateTempPrivate is os.CreateTemp with the file private from the start, as CreatePrivate.
// The last "*" in pattern is replaced by a random string (appended when there is none).
func CreateTempPrivate(dir, pattern string) (*os.File, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	if strings.ContainsRune(pattern, filepath.Separator) || strings.ContainsRune(pattern, '/') {
		return nil, &fs.PathError{Op: "createtemp", Path: pattern, Err: errors.New("pattern contains path separator")}
	}
	prefix, suffix := pattern, ""
	if i := strings.LastIndexByte(pattern, '*'); i >= 0 {
		prefix, suffix = pattern[:i], pattern[i+1:]
	}
	var b [8]byte
	for try := 0; ; try++ {
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		f, err := CreatePrivate(filepath.Join(dir, prefix+hex.EncodeToString(b[:])+suffix))
		if errors.Is(err, fs.ErrExist) && try < 100 {
			continue
		}
		return f, err
	}
}
