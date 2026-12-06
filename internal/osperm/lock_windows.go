//go:build windows

package osperm

import "golang.org/x/sys/windows"

// LockOverlapped returns the OVERLAPPED that places a LockFileEx/UnlockFileEx byte lock at
// byte 2^62, far past any content: a byte-range lock on Windows is mandatory, so a lock on the
// first byte would keep everyone (the holder's other handles included) from reading it.
func LockOverlapped() *windows.Overlapped { return &windows.Overlapped{OffsetHigh: 1 << 30} }
