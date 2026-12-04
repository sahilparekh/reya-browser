//go:build darwin

package proc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// darwinZombie is SZOMB from <sys/proc.h>: exited, not yet reaped.
const darwinZombie = 5

// psTimeout bounds the `ps` fallback.
const psTimeout = 10 * time.Second

// listProcesses asks the kernel for the process table (kern.proc.all) and reads each argv through
// kern.procargs2, which is exact and never truncated. If sysctl is unavailable it falls back to
// `ps -axww`, whose -ww keeps long command lines whole.
func listProcesses() ([]Process, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return listPS(context.Background())
	}
	out := make([]Process, 0, len(kps))
	for i := range kps {
		p := fromKinfo(&kps[i])
		if p.PID == 0 {
			continue
		}
		fillArgs(&p)
		out = append(out, p)
	}
	return out, nil
}

func processInfo(pid int) (Process, error) {
	if pid <= 0 {
		return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return psInfo(pid)
	}
	if len(kps) == 0 {
		return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	p := fromKinfo(&kps[0])
	fillArgs(&p)
	return p, nil
}

func fromKinfo(k *unix.KinfoProc) Process {
	st := k.Proc.P_starttime
	return Process{
		PID:    int(k.Proc.P_pid),
		PPID:   int(k.Eproc.Ppid),
		Start:  uint64(st.Sec)*1_000_000 + uint64(st.Usec),
		Zombie: k.Proc.P_stat == darwinZombie,
	}
}

// fillArgs reads argv with kern.procargs2. It fails for zombies and for other users' processes;
// those keep Args nil.
func fillArgs(p *Process) {
	if p.Zombie {
		return
	}
	raw, err := unix.SysctlRaw("kern.procargs2", p.PID)
	if err != nil {
		return
	}
	if args, ok := parseProcargs2(raw); ok {
		p.Args = args
		p.Cmdline = joinArgs(args)
		p.Exe = procargsExe(raw)
	}
}

// listPS runs `ps -axww -o pid=,ppid=,command=`.
func listPS(ctx context.Context) ([]Process, error) {
	ctx, cancel := context.WithTimeout(ctx, psTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,ppid=,command=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	return parsePS(out)
}

func psInfo(pid int) (Process, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-o", "pid=,ppid=,command=", "-p", strconv.Itoa(pid)).Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(bytes.TrimSpace(out)) == 0 {
		// ps exits 1 when the pid does not exist.
		return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
	}
	if err != nil {
		return Process{}, fmt.Errorf("ps: %w", err)
	}
	ps, err := parsePS(out)
	if err != nil {
		return Process{}, err
	}
	for _, p := range ps {
		if p.PID == pid {
			return p, nil
		}
	}
	return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
}
