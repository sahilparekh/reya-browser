//go:build !unix && !windows

package tabs

import "os"

const openUploadFlags = os.O_RDONLY

// links cannot be counted here: report more than one so the file is refused.
func links(*os.File, os.FileInfo) uint64 { return 2 }

func systemDenied() []string { return nil }
