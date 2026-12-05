//go:build !unix

package proc

import (
	"runtime"
	"syscall"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func sendSignal(int, syscall.Signal) error {
	return action.New(CodeUnsupported, "signals are not supported on "+runtime.GOOS, "Reya Browser supports macOS and Linux.")
}
