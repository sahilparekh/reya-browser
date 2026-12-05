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

// listProcesses takes a Toolhelp snapshot for pids and parents, then opens each process for
// its exact command line, executable and creation time. A process that cannot be opened
// (another user's, or a protected one) is listed with Args nil.
func listProcesses() ([]Process, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []Process
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		pid := int(e.ProcessID)
		if pid == 0 {
			continue // the idle process
		}
		p := Process{PID: pid, PPID: int(e.ParentProcessID), Zombie: e.Threads == 0}
		fillProcess(&p)
		out = append(out, p)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	return out, nil
}

// processInfo opens one process. A pid that does not exist gives errNotFound; one that exists
// but cannot be opened is returned with only its pid.
func processInfo(pid int) (Process, error) {
	if pid <= 0 {
		return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	if err != nil {
		return Process{PID: pid}, nil
	}
	defer windows.CloseHandle(h)
	p := Process{PID: pid}
	var bi windows.PROCESS_BASIC_INFORMATION
	if windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&bi), uint32(unsafe.Sizeof(bi)), nil) == nil {
		p.PPID = int(bi.InheritedFromUniqueProcessId)
	}
	readProcess(h, &p)
	return p, nil
}

// fillProcess adds what opening the process tells to a snapshot entry.
func fillProcess(p *Process) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.PID))
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	readProcess(h, p)
}

func readProcess(h windows.Handle, p *Process) {
	if start, err := creationTime(h); err == nil {
		p.Start = start
	}
	var code uint32
	if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
		p.Zombie = true // exited; the process object lives on while handles to it are open
	}
	if p.Zombie {
		return
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) == nil {
		p.Exe = windows.UTF16ToString(buf[:n])
	}
	if line, ok := commandLine(h); ok {
		if args, err := windows.DecomposeCommandLine(line); err == nil && len(args) > 0 {
			p.Args = args
			p.Cmdline = joinArgs(args)
		}
	}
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
