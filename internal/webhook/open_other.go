//go:build !unix

package webhook

import "os"

// openNoFollow opens a file for reading; the file type is checked on the open file.
func openNoFollow(path string) (*os.File, error) { return os.Open(path) }
