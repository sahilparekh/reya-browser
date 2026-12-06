//go:build !unix && !windows

package launcher

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const lockThreadForChild = false

type procSys struct{}

func attachPipes(*exec.Cmd, *os.File, *os.File) error {
	return errors.New("launching a browser is not supported on this system")
}

func (p *process) afterStart() error { return nil }

func (p *process) afterReap() {}

func (p *process) drainGroup(time.Duration) ([]int, error) { return nil, nil }

func (p *process) releaseGroup() {}

// terminationNote: only Windows has processes that are part-way through terminating.
func terminationNote(int) string { return "" }

func (p *process) killGroup(syscall.Signal) error { return errors.ErrUnsupported }

func exitSignal(*os.ProcessState) (string, bool) { return "", false }

func waitExited(int) error { return errors.ErrUnsupported }

func (p *process) startDiagnosis() string { return "" }

func (p *process) reapDiagnosis() string { return "" }
