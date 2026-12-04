//go:build unix

package stealth

import "syscall"

// oNoFollow makes opening a symlink fail instead of following it.
const oNoFollow = syscall.O_NOFOLLOW

// oNonBlock keeps opening a FIFO from waiting for a writer.
const oNonBlock = syscall.O_NONBLOCK
