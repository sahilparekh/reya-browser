//go:build !linux && !darwin && !windows

package proc

import (
	"runtime"

	"github.com/sahilparekh/reya-browser/internal/action"
)

func errUnsupported() error {
	return action.New(CodeUnsupported, "process inspection is not supported on "+runtime.GOOS, "Reya Browser supports macOS and Linux.")
}

func listProcesses() ([]Process, error) { return nil, errUnsupported() }
func processInfo(int) (Process, error)  { return Process{}, errUnsupported() }
