//go:build windows

package proc

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// stillActive is the exit code GetExitCodeProcess reports for a running process.
const stillActive = 259

// listProcesses takes a Toolhelp snapshot for pids and parents, then opens each process for its
// creation time and whether it has exited. Its executable and exact command line are read through
// winDetails: once per process instance, off this goroutine, waiting at most detailTimeout for
// any one process, so a process the system is slow to answer for (one being torn down on a
// loaded machine) cannot hold the listing. A process that cannot be opened (another user's, or a
// protected one), or whose command line was not read in time, is listed with Args nil.
func listProcesses() ([]Process, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []Process
	var want []detailKey
	live := map[detailKey]bool{}
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		pid := int(e.ProcessID)
		if pid == 0 {
			continue // the idle process
		}
		p := Process{PID: pid, PPID: int(e.ParentProcessID), Zombie: e.Threads == 0}
		if fillProcess(&p) {
			k := detailKey{pid, p.Start}
			want = append(want, k)
			live[k] = true
		}
		out = append(out, p)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	got := winDetails.get(want)
	for i := range out {
		if d, ok := got[detailKey{out[i].PID, out[i].Start}]; ok {
			d.apply(&out[i])
		}
	}
	winDetails.keep(live)
	return out, nil
}

// processInfo opens one process. A pid that does not exist gives errNotFound; one that exists
// but cannot be opened is returned with only its pid.
func processInfo(pid int) (Process, error) {
	if pid <= 0 {
		return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	h, err := openForInfo(pid)
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	if err != nil {
		return Process{PID: pid}, nil
	}
	p := Process{PID: pid}
	var bi windows.PROCESS_BASIC_INFORMATION
	if windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&bi), uint32(unsafe.Sizeof(bi)), nil) == nil {
		p.PPID = int(bi.InheritedFromUniqueProcessId)
	}
	more := readState(h, &p)
	windows.CloseHandle(h)
	if more {
		k := detailKey{pid, p.Start}
		if d, ok := winDetails.get([]detailKey{k})[k]; ok {
			d.apply(&p)
		}
	}
	return p, nil
}

// fillProcess adds what opening the process tells at once to a snapshot entry. It reports
// whether the process's details are still to be read: it could be opened, its creation time is
// known, and it has not terminated.
func fillProcess(p *Process) bool {
	h, err := openForInfo(p.PID)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	return readState(h, p)
}

// openForInfo opens a process to read it: with SYNCHRONIZE as well when that is granted, so
// readState can tell a process that has terminated from one still terminating.
func openForInfo(pid int) (windows.Handle, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		h, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	}
	return h, err
}

// terminated reports whether a process whose exit code is set has finished terminating. The
// exit code is set as soon as termination begins; the process has let go of its files only once
// its handle is signalled, which a thread still inside the kernel (waiting for I/O a driver has
// not completed) can delay for a long time. A handle without SYNCHRONIZE cannot be waited on, and
// then the exit code is taken as the answer.
func terminated(h windows.Handle) bool {
	ev, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return true
	}
	return ev == windows.WAIT_OBJECT_0
}

// readState reads what the handle answers at once: the creation time and whether the process
// has exited. It reports whether the executable and command line are still to be read (see
// fillProcess); a process without a known creation time is not read, since its answer could not
// be tied to the instance.
func readState(h windows.Handle, p *Process) bool {
	start, err := creationTime(h)
	if err == nil {
		p.Start = start
	}
	var code uint32
	if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
		if terminated(h) {
			p.Zombie = true // exited; the process object lives on while handles to it are open
			return false
		}
		// Its termination has begun and not finished: it runs nothing, but may still hold files.
		// Its command line is still read, so a sweep or a check of the profile finds it.
		p.Exiting = true
	}
	return p.Start != 0
}

// winDetails reads executables and command lines for every listing and Info.
var winDetails = newDetailReader(readDetails, detailTimeout, detailWorkers)

// readDetails opens the process again, checks that it is still the instance k names, and reads
// its executable and command line.
func readDetails(k detailKey) details {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(k.pid))
	if err != nil {
		return details{}
	}
	defer windows.CloseHandle(h)
	if start, err := creationTime(h); err != nil || start != k.start {
		return details{}
	}
	d := details{ok: true}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) == nil {
		d.exe = windows.UTF16ToString(buf[:n])
	}
	if line, ok := commandLine(h); ok {
		if args, err := windows.DecomposeCommandLine(line); err == nil && len(args) > 0 {
			d.args = args
		}
	}
	return d
}

// commandLine reads the process's command line (ProcessCommandLineInformation, Windows 8.1
// and later): a UNICODE_STRING followed by its characters.
func commandLine(h windows.Handle) (string, bool) {
	size := uint32(4096)
	for range 4 {
		buf := make([]byte, size)
		var ret uint32
		err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), size, &ret)
		if errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH) || errors.Is(err, windows.STATUS_BUFFER_TOO_SMALL) ||
			errors.Is(err, windows.STATUS_BUFFER_OVERFLOW) {
			if ret <= size {
				ret = size * 2
			}
			size = ret
			continue
		}
		if err != nil {
			return "", false
		}
		us := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0]))
		if us.Buffer == nil || us.Length == 0 {
			return "", false
		}
		return windows.UTF16ToString(unsafe.Slice(us.Buffer, us.Length/2)), true
	}
	return "", false
}
