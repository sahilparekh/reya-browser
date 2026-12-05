//go:build windows

package fakebrowser

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/sahilparekh/reya-browser/internal/proc"
)

// debugPipes returns the handles named by --remote-debugging-io-pipes=<read>,<write>, as
// Chrome reads them on Windows, made non-inheritable so helpers do not keep them open.
func debugPipes() (in, out *os.File) {
	for _, a := range os.Args[1:] {
		v, ok := strings.CutPrefix(a, "--remote-debugging-io-pipes=")
		if !ok {
			continue
		}
		r, w, ok := strings.Cut(v, ",")
		if !ok {
			return nil, nil
		}
		rh, err1 := strconv.ParseUint(r, 10, 64)
		wh, err2 := strconv.ParseUint(w, 10, 64)
		if err1 != nil || err2 != nil {
			return nil, nil
		}
		for _, h := range []uint64{rh, wh} {
			_ = windows.SetHandleInformation(windows.Handle(h), windows.HANDLE_FLAG_INHERIT, 0)
		}
		return os.NewFile(uintptr(rh), "cdp-in"), os.NewFile(uintptr(wh), "cdp-out")
	}
	return nil, nil
}

// parentGone reports whether the parent has exited: Windows never changes a process's parent
// pid, so an orphan has to ask.
func parentGone(parent int) bool {
	p, err := proc.Info(parent)
	return proc.IsNotFound(err) || (err == nil && p.Zombie)
}
