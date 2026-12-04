//go:build !unix

package cookiestore

import "os"

// processAlive cannot check other processes here, so it assumes the worst.
func processAlive(pid int) bool { return pid > 0 }

// openNoFollow opens path read-only (the caller has checked with Lstat
// that it is a regular file).
func openNoFollow(path string) (*os.File, error) { return os.Open(path) }
