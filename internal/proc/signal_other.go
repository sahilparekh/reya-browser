//go:build !unix && !windows

package proc

import (
	"runtime"
	"syscall"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func sendSignal(int, uint64, syscall.Signal) error {
	return action.New(CodeUnsupported, "signals are not supported on "+runtime.GOOS, "Reya Browser supports macOS and Linux.")
}
