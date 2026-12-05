package osperm

import (
	"os"
	"runtime"
	"time"
)

// replaceRetry bounds how long Replace retries on Windows while another process has the target
// open.
const replaceRetry = 2 * time.Second

// Replace renames from over to, atomically. On Unix it is os.Rename. On Windows a file another
// process holds open without delete sharing (an antivirus scan, a reader at that instant) makes
// the rename fail for a moment, so it is retried for a short while.
func Replace(from, to string) error {
	err := os.Rename(from, to)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	deadline := time.Now().Add(replaceRetry)
	for wait := 10 * time.Millisecond; isSharingViolation(err) && time.Now().Before(deadline); wait = min(wait*2, 200*time.Millisecond) {
		time.Sleep(wait)
		err = os.Rename(from, to)
	}
	return err
}
