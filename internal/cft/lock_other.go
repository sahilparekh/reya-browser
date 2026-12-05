//go:build !unix && !windows

package cft

import "os"

// Without flock only the in-process lock applies.
func tryFileLock(*os.File) (bool, error) { return true, nil }

func unlockFile(*os.File) {}

func trySharedLock(*os.File) (bool, error) { return true, nil }
