//go:build !unix && !windows

package replay

import "os"

// openNoFollow opens a file for reading. Without O_NOFOLLOW the caller's check of the opened
// file (a regular file) is what refuses a link.
func openNoFollow(path string) (*os.File, error) {
	return os.Open(path)
}
