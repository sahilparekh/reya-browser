//go:build unix

package apikey

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// openFlags open the key file without following a link and without blocking on a FIFO.
const openFlags = os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// checkOwner refuses a file that belongs to another user.
func checkOwner(fi fs.FileInfo, path string) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("apikey: %s belongs to another user", path)
	}
	return nil
}
