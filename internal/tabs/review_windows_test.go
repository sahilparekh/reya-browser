//go:build windows

package tabs

// Review tests: Windows path handling of agent- and page-supplied names.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// An upload path an agent (or text on a page) supplies is resolved with filepath.EvalSymlinks
// before the root allow-list is consulted. On Windows a UNC path (\\host\share\x) is absolute,
// so resolving it opens a connection to host: SMB/WebDAV, with the user's NTLM credentials.
// This stands in for a remote host with a local named pipe (\\.\pipe\name), which the same
// code opens: a connection to the pipe proves the path was touched although it is outside
// every root. (If the runner's Lstat does not open pipes, the test passes without proving
// anything; try \\localhost\pipe\name by hand.)
func TestReviewUploadPathTouchedBeforePolicy(t *testing.T) {
	name := fmt.Sprintf(`\\.\pipe\reya-review-%d`, time.Now().UnixNano())
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateNamedPipe(p, windows.PIPE_ACCESS_DUPLEX,
		windows.PIPE_TYPE_BYTE|windows.PIPE_WAIT, 4, 512, 512, 0, nil)
	if err != nil {
		t.Skip("cannot create a named pipe:", err)
	}
	defer windows.CloseHandle(h)
	connected := make(chan struct{}, 1)
	go func() {
		err := windows.ConnectNamedPipe(h, nil)
		if err == nil || err == windows.ERROR_PIPE_CONNECTED {
			connected <- struct{}{}
		}
	}()

	pol := UploadPolicy{Roots: []string{t.TempDir()}}
	_, cerr := pol.Check(name + `\x.txt`)
	_, cerr2 := pol.Check(name)
	if cerr == nil || cerr2 == nil {
		t.Errorf("a device path outside every root was allowed: %v / %v", cerr, cerr2)
	}
	select {
	case <-connected:
		t.Errorf("UploadPolicy.Check opened %s before refusing it; a UNC path would reach a remote host the same way", name)
	case <-time.After(2 * time.Second):
		// Unblock the server goroutine.
		if c, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0); err == nil {
			windows.CloseHandle(c)
		}
	}
}

// Download names come from the page (Content-Disposition, the download attribute). SafeName
// keeps Windows device names and characters Windows refuses, so a page can make every save
// under such a name fail, or aim it at a device (NUL, CONOUT$).
func TestReviewSafeNameWindowsDeviceNames(t *testing.T) {
	device := func(n string) bool {
		base, _, _ := strings.Cut(n, ".")
		base = strings.ToUpper(strings.TrimRight(base, " "))
		switch base {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return true
		}
		r := []rune(base)
		return len(r) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) &&
			strings.ContainsRune("0123456789¹²³", r[3])
	}
	for _, in := range []string{"CON", "nul.txt", "COM1.pdf", "lpt¹.zip", "CONOUT$", "a<b>.txt", "x|y.pdf", `q"?.txt`, "s*.bin"} {
		out := SafeName(in)
		if device(out) || strings.ContainsAny(out, `<>"|?*`) {
			t.Errorf("SafeName(%q) = %q: not a usable Windows file name", in, out)
		}
	}
}
