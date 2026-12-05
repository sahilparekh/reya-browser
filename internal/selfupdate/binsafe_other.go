//go:build !unix && !windows

package selfupdate

import "io/fs"

const safeExample = "a directory of your own"

// unsafeEntry cannot judge ownership on this system, so it refuses.
func unsafeEntry(string, fs.FileInfo) string { return "cannot be checked on this system" }

func foreignOwner(string, fs.FileInfo) string { return "cannot be checked on this system" }
