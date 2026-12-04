//go:build !unix

package httpapi

import "io/fs"

// checkOwner cannot tell owners apart on this system.
func checkOwner(fs.FileInfo, string) error { return nil }
