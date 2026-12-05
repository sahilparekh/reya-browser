//go:build !unix && !windows

package vault

import (
	"errors"
	"log/slog"
	"os"
)

// The vault supports macOS and Linux. On other systems file ownership cannot be
// checked, so opening a vault fails with VAULT_PERMISSIONS.

const oNoFollow = 0

func isSymlinkLoop(error) bool { return false }

func fileOwner(os.FileInfo) (uint32, bool) { return 0, false }

var errLocked = errors.New("vault lock is held by another process")

func lockFile(*os.File, bool) error {
	return errors.New("file locking is not supported on this system")
}

func unlockFile(*os.File) error { return nil }

func syncDirOS(string) (bool, error) { return false, nil }

func privateOS(string, *os.File, os.FileInfo, *slog.Logger) (bool, error) { return false, nil }

func keyFileOS(*os.File, os.FileInfo, string, os.FileInfo) (bool, error) { return false, nil }
