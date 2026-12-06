//go:build unix

package launcher

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

// procSys has no per-OS state on Unix: the process group id is the pid.
type procSys struct{}

// attachPipes hands the browser its CDP pipes as fds 3 and 4.
func attachPipes(cmd *exec.Cmd, childIn, childOut *os.File) error {
	cmd.ExtraFiles = []*os.File{childIn, childOut}
	cmd.SysProcAttr = sysProcAttr()
	return nil
}

func (p *process) afterStart() error { return nil }

func (p *process) afterReap() {}

// drainGroup has nothing to confirm on Unix: the process group was signalled while the main
// process was unreaped, and the user-data-dir sweep finds what is left.
func (p *process) drainGroup(time.Duration) (running, finishing []int, err error) {
	return nil, nil, nil
}

// mainExiting: a Unix process has no state between running and exited.
func (p *process) mainExiting() bool { return false }

// noInherit has nothing to do on Unix: os.Pipe makes close-on-exec descriptors, and a child gets
// only the ones passed to it.
func noInherit(...*os.File) error { return nil }

func (p *process) releaseGroup() {}

// terminationNote: only Windows has processes that are part-way through terminating.
func terminationNote(int) string { return "" }

// killGroup sends sig to the browser's process group.
func (p *process) killGroup(sig syscall.Signal) error { return killGroup(p.pid, sig) }

// exitSignal names the signal that ended the process, if one did.
func exitSignal(st *os.ProcessState) (string, bool) {
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal().String(), true
	}
	return "", false
}

// killGroup sends sig to the process group pgid.
func killGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return syscall.EINVAL
	}
	return syscall.Kill(-pgid, sig)
}

// startDiagnosis adds nothing on Unix: the browser's last output says enough.
func (p *process) startDiagnosis() string { return "" }

func (p *process) reapDiagnosis() string { return "" }
