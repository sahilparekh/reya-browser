//go:build windows

package launcher

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const lockThreadForChild = false

// procSys holds the job object the browser runs in. Every process the browser starts joins the
// job, the job ends them all at once (TerminateJobObject), and because it is created with
// KILL_ON_JOB_CLOSE the OS ends them too when the last handle closes: when this process dies
// without closing the browser, as the parent-death signal does on Linux.
type procSys struct {
	job windows.Handle
}

// attachPipes hands the browser its CDP pipes as inherited handles. Windows has no fds 3 and
// 4: the handles are made inheritable, passed in the explicit inherit list (so no other child
// started meanwhile gets them), and named on the command line with
// --remote-debugging-io-pipes=<read>,<write>, read being the end the browser reads commands
// from. The browser starts in a process group of its own, so a Ctrl-C in the daemon's console
// does not reach it.
func attachPipes(cmd *exec.Cmd, childIn, childOut *os.File) error {
	in, out := windows.Handle(childIn.Fd()), windows.Handle(childOut.Fd())
	for _, h := range []windows.Handle{in, out} {
		if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return err
		}
	}
	cmd.Args = append(cmd.Args, pipeSwitch(uintptr(in), uintptr(out)))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(in), syscall.Handle(out)},
		// Suspended, so it joins its job before it can start any helper (afterStart resumes it).
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_SUSPENDED,
	}
	return nil
}

// pipeSwitch is the switch naming the browser's ends of the CDP pipes.
func pipeSwitch(in, out uintptr) string {
	return "--remote-debugging-io-pipes=" + strconv.FormatUint(uint64(in), 10) + "," + strconv.FormatUint(uint64(out), 10)
}

// ntResumeProcess resumes every thread of a process. exec does not hand back the main thread's
// handle, so the suspended browser is resumed through its process handle.
var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// afterStart puts the browser, started suspended, in a new kill-on-close job and only then
// resumes it, so no helper it starts can be outside the job. If the job cannot be made or
// joined, or the process cannot be resumed, the error is returned and the caller kills the
// still-suspended browser: a browser whose helpers could outlive the service is never run.
func (p *process) afterStart() error {
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME, false, uint32(p.pid))
	if err != nil {
		return fmt.Errorf("opening the browser process: %w", err)
	}
	defer windows.CloseHandle(h)
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("creating a job object for the browser: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("setting up the browser's job object: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		_ = windows.CloseHandle(job)
		return fmt.Errorf("putting the browser in its job object: %w", err)
	}
	p.mu.Lock()
	p.sys.job = job
	p.mu.Unlock()
	if err := ntResumeProcess.Find(); err != nil {
		return fmt.Errorf("resuming the browser: %w", err)
	}
	if st, _, _ := ntResumeProcess.Call(uintptr(h)); st != 0 {
		return fmt.Errorf("resuming the browser: %w", windows.NTStatus(st))
	}
	return nil
}

// afterReap closes the job once the main process is gone, which ends any helper still in it.
// The caller holds p.mu.
func (p *process) afterReap() {
	if p.sys.job != 0 {
		_ = windows.CloseHandle(p.sys.job)
		p.sys.job = 0
	}
}

// killGroup ends every process of the job; without a job, the main process alone. Windows has
// no signal for this: SIGTERM and SIGKILL both terminate. The caller holds p.mu and has checked
// that the main process is not reaped.
func (p *process) killGroup(syscall.Signal) error {
	if p.sys.job != 0 {
		return windows.TerminateJobObject(p.sys.job, 1)
	}
	if p.cmd.Process == nil {
		return errors.New("no process")
	}
	return p.cmd.Process.Kill()
}

// exitSignal: no signal ends a Windows process.
func exitSignal(*os.ProcessState) (string, bool) { return "", false }

// waitExited is not needed on Windows: the pid cannot be reused while exec holds the process
// handle, and the job, not the pid, is what killGroup ends.
func waitExited(int) error { return errors.ErrUnsupported }

// startDiagnosis says, for a start-up timeout, how much processor time the browser's main
// process has used: none means it never ran (still suspended, or not scheduled), some means it
// ran and the delay was in what it did.
func (p *process) startDiagnosis() string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.pid))
	if err != nil {
		return "process state unknown: " + err.Error()
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return "process times unknown: " + err.Error()
	}
	cpu := func(t windows.Filetime) int64 { return (int64(t.HighDateTime)<<32 | int64(t.LowDateTime)) / 10000 }
	return fmt.Sprintf("the browser process used %d ms of processor time (%d ms kernel)", cpu(kernel)+cpu(user), cpu(kernel))
}
