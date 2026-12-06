//go:build windows

package launcher

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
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
	// members are the processes that were in the job when it was first ended, each held open so
	// its exit can be waited for. The job's own process list is not enough: it has been seen
	// empty while a process the job had just ended was still exiting.
	members []jobMember
	// resumed says how the suspended start was resumed, for a start-up timeout's message.
	resumed   string
	resumedAt time.Time
}

// jobMember is one process of the browser's job, open for waiting.
type jobMember struct {
	pid int
	h   windows.Handle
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

// ntResumeProcess resumes every thread of a process. It is the fallback when the browser's
// threads cannot be listed (resumeProcess).
var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

var (
	kernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	procSuspendThread         = kernel32.NewProc("SuspendThread")
	procIsProcessInJob        = kernel32.NewProc("IsProcessInJob")
	procQueryProcessCycleTime = kernel32.NewProc("QueryProcessCycleTime")
	procGlobalMemoryStatusEx  = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetProcessMemoryInfo  = kernel32.NewProc("K32GetProcessMemoryInfo")
)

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
	note, err := resumeProcess(h, p.pid)
	p.mu.Lock()
	p.sys.resumed, p.sys.resumedAt = note, time.Now()
	p.mu.Unlock()
	if err != nil {
		return fmt.Errorf("resuming the browser: %w", err)
	}
	return nil
}

// resumeProcess lets a process started suspended run. Each of its threads (one, at this point)
// is resumed with ResumeThread until the call reports that the thread runs: ResumeThread returns
// the suspend count the thread had, and only a count of 1 or 0 means it is running afterwards.
// When the threads cannot be listed or opened, the whole process is resumed once through its
// handle instead. The note says what was done, for a start-up timeout's message.
func resumeProcess(h windows.Handle, pid int) (note string, err error) {
	tids, terr := threadIDs(pid)
	var notes []string
	resumed := 0
	for _, tid := range tids {
		th, oerr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, tid)
		if oerr != nil {
			notes = append(notes, fmt.Sprintf("thread %d not opened (%v)", tid, oerr))
			continue
		}
		first, calls := uint32(0), 0
		var rerr error
		for calls < 16 {
			prev, e := windows.ResumeThread(th)
			if e != nil {
				rerr = e
				break
			}
			if calls == 0 {
				first = prev
			}
			calls++
			if prev <= 1 {
				break
			}
		}
		_ = windows.CloseHandle(th)
		if rerr != nil {
			notes = append(notes, fmt.Sprintf("thread %d not resumed (%v)", tid, rerr))
			continue
		}
		resumed++
		notes = append(notes, fmt.Sprintf("thread %d resumed from suspend count %d", tid, first))
	}
	if resumed > 0 {
		return strings.Join(notes, ", "), nil
	}
	if terr != nil {
		notes = append(notes, "threads not listed ("+terr.Error()+")")
	} else if len(tids) == 0 {
		notes = append(notes, "no thread listed")
	}
	if err := ntResumeProcess.Find(); err != nil {
		return strings.Join(notes, ", "), err
	}
	if st, _, _ := ntResumeProcess.Call(uintptr(h)); st != 0 {
		return strings.Join(notes, ", "), windows.NTStatus(st)
	}
	notes = append(notes, "resumed as a whole process")
	return strings.Join(notes, ", "), nil
}

// threadIDs lists the threads of pid (a Toolhelp snapshot of the system's threads).
func threadIDs(pid int) ([]uint32, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)
	var e windows.ThreadEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []uint32
	for err = windows.Thread32First(snap, &e); err == nil; err = windows.Thread32Next(snap, &e) {
		if int(e.OwnerProcessID) == pid {
			out = append(out, e.ThreadID)
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return out, err
	}
	return out, nil
}

// afterReap ends any helper still in the job once the main process is gone. The handle stays
// open so Close can confirm every process gone (drainGroup); releaseGroup closes it. The caller
// holds p.mu.
func (p *process) afterReap() {
	if p.sys.job != 0 {
		_ = p.endJobLocked()
	}
}

// endJobLocked opens every process the job lists, so its exit can be waited for, and then ends
// the job. The order matters: once the job is ended its list may no longer name a process that
// still needs time to finish exiting. The caller holds p.mu and has checked that there is a
// job.
func (p *process) endJobLocked() error {
	pids, lerr := jobPIDs(p.sys.job)
	for _, pid := range pids {
		if slices.ContainsFunc(p.sys.members, func(m jobMember) bool { return m.pid == pid }) {
			continue
		}
		h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err != nil {
			continue // gone already, or not ours to open: the job still ends it
		}
		// The pid may have passed to another process since it was listed.
		var in int32
		if r, _, _ := procIsProcessInJob.Call(uintptr(h), uintptr(p.sys.job), uintptr(unsafe.Pointer(&in))); r == 0 || in == 0 {
			_ = windows.CloseHandle(h)
			continue
		}
		p.sys.members = append(p.sys.members, jobMember{pid: pid, h: h})
	}
	if err := windows.TerminateJobObject(p.sys.job, 1); err != nil {
		return err
	}
	return lerr
}

// drainGroup ends every process left in the browser's job and waits, up to timeout, until each
// has terminated (its handle is signalled) and the main process is reaped. It returns the pids
// not seen to terminate: none means every process the browser started is gone, because the
// browser started suspended inside the job and the job allows no breakaway.
//
// The job's list alone does not say a process still runs: a process stays associated with its
// job until it has terminated and every reference to it is released, and the handles held in
// members (or anyone else's) are such references. So each listed process is looked at, and one
// that has terminated counts as gone.
//
// A process whose exit code is set but whose handle is not signalled has not terminated: its
// termination has begun (TerminateJobObject sets the code at once) but the kernel has not
// finished tearing it down (a thread of it may still be inside the kernel, waiting for I/O a
// driver has not completed, and closing its handles can wait on file system filters), and until
// it has, the process keeps its open files. It runs no code any more, so once every process left
// is in that state, the wait ends after finishingGrace (waitGroup) and those processes are
// returned as finishing.
func (p *process) drainGroup(timeout time.Duration) (running, finishing []int, err error) {
	deadline := time.Now().Add(timeout)
	p.mu.Lock()
	job := p.sys.job
	if job != 0 {
		err = p.endJobLocked()
	}
	members := slices.Clone(p.sys.members)
	p.mu.Unlock()
	if job == 0 {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("ending the browser's job: %w", err)
	}
	// Whatever joined the job after it was listed was ended with it: every process the job
	// still lists, and every one held open, must be confirmed gone.
	look := func() ([]groupProcess, error) {
		seen := make([]groupProcess, 0, len(members))
		for _, m := range members {
			seen = append(seen, lookAt(job, m.h, m.pid))
		}
		pids, err := jobPIDs(job)
		if err != nil {
			return seen, fmt.Errorf("listing the browser's job: %w", err)
		}
		for _, pid := range pids {
			if !slices.ContainsFunc(members, func(m jobMember) bool { return m.pid == pid }) {
				seen = append(seen, openAndLookAt(job, pid))
			}
		}
		return seen, nil
	}
	running, finishing, err = waitGroup(look, deadline)
	if err != nil || len(running)+len(finishing) > 0 {
		return running, finishing, err
	}
	// The main process has exited; let its reap land before Close reads it.
	p.waitDone(max(time.Until(deadline), 2*time.Second))
	return nil, nil, nil
}

// mainExiting reports whether the main process has stopped but not finished its termination:
// its exit code is set and its handle is not signalled.
func (p *process) mainExiting() bool { return terminationNote(p.pid) != "" }

// noInherit makes our ends of the browser's pipes non-inheritable. os.Pipe creates both ends
// inheritable; os/exec passes a child only the handles in its explicit list
// (PROC_THREAD_ATTRIBUTE_HANDLE_LIST), so ours are never handed out today, but a handle that
// cannot be inherited stays ours whoever starts a process in this one, and however.
func noInherit(fs ...*os.File) error {
	for _, f := range fs {
		if err := windows.SetHandleInformation(windows.Handle(f.Fd()), windows.HANDLE_FLAG_INHERIT, 0); err != nil {
			return fmt.Errorf("making a pipe handle non-inheritable: %w", err)
		}
	}
	return nil
}

// openAndLookAt looks at a process the job lists that is not held open. A pid that cannot be
// opened because no process has it is gone; one that cannot be opened for another reason is not
// confirmed.
func openAndLookAt(job windows.Handle, pid int) groupProcess {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return groupProcess{PID: pid, NotFound: errors.Is(err, windows.ERROR_INVALID_PARAMETER)}
	}
	defer windows.CloseHandle(h)
	return lookAt(job, h, pid)
}

// lookAt reads, through h (opened with SYNCHRONIZE and PROCESS_QUERY_LIMITED_INFORMATION),
// whether the process has terminated (its handle is signalled), whether its exit code is set,
// and whether it is still in job. When IsProcessInJob fails the process is taken to be in the
// job.
func lookAt(job, h windows.Handle, pid int) groupProcess {
	g := groupProcess{PID: pid, Opened: true, InJob: true}
	var in int32
	if r, _, _ := procIsProcessInJob.Call(uintptr(h), uintptr(job), uintptr(unsafe.Pointer(&in))); r != 0 {
		g.InJob = in != 0
	}
	if ev, _ := windows.WaitForSingleObject(h, 0); ev == windows.WAIT_OBJECT_0 {
		g.Signalled = true
	}
	var code uint32
	if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
		g.Exited = true
	}
	return g
}

// terminationNote says, for a process not seen to exit, whether its termination has begun but
// not finished (its exit code is set, its handle is not signalled): one of its threads is still
// inside the kernel, and the process keeps its open files until that thread returns.
func terminationNote(pid int) string {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) != nil || code == stillActive {
		return ""
	}
	if ev, _ := windows.WaitForSingleObject(h, 0); ev == windows.WAIT_OBJECT_0 {
		return ""
	}
	return fmt.Sprintf("exit code %d set, termination not finished", code)
}

// stillActive is the exit code GetExitCodeProcess reports for a process that has not terminated.
const stillActive = 259

// releaseGroup closes the job handle and the handles of its processes. Any process still in the
// job is ended by the OS (KILL_ON_JOB_CLOSE). Close calls it only once the job is confirmed
// empty of running processes, so that a later Close can look at the same processes again.
func (p *process) releaseGroup() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range p.sys.members {
		_ = windows.CloseHandle(m.h)
	}
	p.sys.members = nil
	if p.sys.job != 0 {
		_ = windows.CloseHandle(p.sys.job)
		p.sys.job = 0
	}
}

// jobPIDs lists the processes in job (JobObjectBasicProcessIdList).
func jobPIDs(job windows.Handle) ([]int, error) {
	// JOBOBJECT_BASIC_PROCESS_ID_LIST: two ULONGs (assigned, listed), then the ULONG_PTR pids
	// from byte 8 on every architecture. A []uintptr keeps the buffer pointer-aligned.
	const head = 8 / int(unsafe.Sizeof(uintptr(0)))
	n := 64
	for range 4 {
		buf := make([]uintptr, head+n)
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicProcessIdList,
			uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf))*uint32(unsafe.Sizeof(uintptr(0))), nil)
		hdr := (*[2]uint32)(unsafe.Pointer(&buf[0]))
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			n = int(hdr[0]) + 16
			continue
		}
		if err != nil {
			return nil, err
		}
		listed := min(int(hdr[1]), n)
		pids := make([]int, 0, listed)
		for _, id := range buf[head : head+listed] {
			pids = append(pids, int(id))
		}
		return pids, nil
	}
	return nil, errors.New("the job's process list kept growing")
}

// killGroup ends every process of the job; without a job, the main process alone. Windows has
// no signal for this: SIGTERM and SIGKILL both terminate. The caller holds p.mu and has checked
// that the main process is not reaped.
func (p *process) killGroup(syscall.Signal) error {
	if p.sys.job != 0 {
		return p.endJobLocked()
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

// startDiagnosis says, for a start-up timeout, what state the browser's main process is in, so
// the message tells a process that never ran (a thread still suspended, no processor cycles, the
// loader not started) from one that ran and stalled, and both from a machine too starved to run
// it (start and resume times, memory load).
func (p *process) startDiagnosis() string {
	p.mu.Lock()
	resumed, at := p.sys.resumed, p.sys.resumedAt
	p.mu.Unlock()
	d := fmt.Sprintf("starting the process took %s and putting it in its job and resuming it %s", p.startTook.Round(time.Millisecond), p.setupTook.Round(time.Millisecond))
	if resumed != "" {
		d += " (" + resumed + ", " + time.Since(at).Round(time.Millisecond).String() + " ago)"
	}
	return d + "; " + processState(p.pid, true)
}

// reapDiagnosis says, for a close whose main process was not reaped, what state that process is
// in: whether it has an exit code yet, and what it still holds.
func (p *process) reapDiagnosis() string { return processState(p.pid, false) }

// processState describes a process for a diagnostic message: whether it has exited, the
// processor time and cycles it used, its threads with their suspend counts, how far its loader
// got, and the machine's memory load. modules adds the loader's state, which is only worth
// reading for a process that should be starting.
func processState(pid int, modules bool) string {
	var parts []string
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		h, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
		modules = false
	}
	if err != nil {
		parts = append(parts, "process state unknown: "+err.Error())
	} else {
		defer windows.CloseHandle(h)
		var code uint32
		switch err := windows.GetExitCodeProcess(h, &code); {
		case err != nil:
			parts = append(parts, "exit code unknown: "+err.Error())
		case code == stillActive:
			parts = append(parts, "the process has not exited")
		default:
			parts = append(parts, fmt.Sprintf("the process has exit code %d", code))
		}
		// An exit code with an unsignalled handle is a termination that has begun and not
		// finished: a thread is still inside the kernel and the process keeps its files.
		if ev, _ := windows.WaitForSingleObject(h, 0); ev == windows.WAIT_OBJECT_0 {
			parts = append(parts, "its handle is signalled")
		} else {
			parts = append(parts, "its handle is not signalled")
		}
		var created, exited, kernel, user windows.Filetime
		if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err == nil {
			cpu := func(t windows.Filetime) int64 { return (int64(t.HighDateTime)<<32 | int64(t.LowDateTime)) / 10000 }
			parts = append(parts, fmt.Sprintf("it used %d ms of processor time (%d ms kernel)", cpu(kernel)+cpu(user), cpu(kernel)))
		}
		var cycles uint64
		if procQueryProcessCycleTime.Find() == nil {
			if r, _, _ := procQueryProcessCycleTime.Call(uintptr(h), uintptr(unsafe.Pointer(&cycles))); r != 0 {
				parts = append(parts, fmt.Sprintf("%d processor cycles", cycles))
			}
		}
		// PROCESS_MEMORY_COUNTERS. No page fault at all means the process never touched its
		// own memory: it has not run a single instruction.
		var mc struct {
			Size                             uint32
			PageFaultCount                   uint32
			PeakWorkingSet, WorkingSet       uintptr
			QuotaPeakPaged, QuotaPaged       uintptr
			QuotaPeakNonPaged, QuotaNonPaged uintptr
			PagefileUsage, PeakPagefileUsage uintptr
		}
		mc.Size = uint32(unsafe.Sizeof(mc))
		if procGetProcessMemoryInfo.Find() == nil {
			if r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&mc)), uintptr(mc.Size)); r != 0 {
				parts = append(parts, fmt.Sprintf("%d page faults, %d KiB in memory", mc.PageFaultCount, mc.WorkingSet>>10))
			}
		}
		if modules {
			parts = append(parts, loaderState(h))
		}
	}
	parts = append(parts, threadState(pid), memoryState())
	return strings.Join(parts, ", ")
}

// loaderState says how far the process's loader got: the modules it has loaded, in load order.
// A process that never ran has no module list to read.
func loaderState(h windows.Handle) string {
	mods := make([]windows.Handle, 256)
	var need uint32
	if err := windows.EnumProcessModulesEx(h, &mods[0], uint32(len(mods))*uint32(unsafe.Sizeof(mods[0])), &need, windows.LIST_MODULES_ALL); err != nil {
		return "its module list cannot be read (" + err.Error() + "), as when the loader has not run yet"
	}
	n := min(int(need)/int(unsafe.Sizeof(mods[0])), len(mods))
	var names []string
	for _, m := range mods[:min(n, 6)] {
		buf := make([]uint16, 260)
		if windows.GetModuleBaseName(h, m, &buf[0], uint32(len(buf))) == nil {
			names = append(names, windows.UTF16ToString(buf))
		}
	}
	return fmt.Sprintf("%d modules loaded (%s)", n, strings.Join(names, " "))
}

// threadState lists the process's threads with their suspend counts. A count is read by
// suspending the thread and resuming it at once (both calls return the previous count), which
// is harmless to a process that is about to be ended.
func threadState(pid int) string {
	tids, err := threadIDs(pid)
	if err != nil {
		return "threads not listed: " + err.Error()
	}
	if len(tids) == 0 {
		return "no threads"
	}
	var counts []string
	for _, tid := range tids[:min(len(tids), 8)] {
		th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, tid)
		if err != nil {
			counts = append(counts, "?")
			continue
		}
		if r, _, _ := procSuspendThread.Call(uintptr(th)); uint32(r) == ^uint32(0) {
			counts = append(counts, "?")
		} else {
			_, _ = windows.ResumeThread(th)
			counts = append(counts, strconv.FormatUint(uint64(uint32(r)), 10))
		}
		_ = windows.CloseHandle(th)
	}
	return fmt.Sprintf("%d threads (suspend counts %s)", len(tids), strings.Join(counts, " "))
}

// memoryState is the machine's memory load (GlobalMemoryStatusEx).
func memoryState() string {
	// MEMORYSTATUSEX
	var m struct {
		Length               uint32
		MemoryLoad           uint32
		TotalPhys            uint64
		AvailPhys            uint64
		TotalPageFile        uint64
		AvailPageFile        uint64
		TotalVirtual         uint64
		AvailVirtual         uint64
		AvailExtendedVirtual uint64
	}
	m.Length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return "memory load unknown"
	}
	return fmt.Sprintf("machine memory load %d%% (%d MiB free, %d MiB of commit left)", m.MemoryLoad, m.AvailPhys>>20, m.AvailPageFile>>20)
}
