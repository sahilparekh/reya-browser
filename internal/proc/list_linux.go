//go:build linux

package proc

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// listProcesses reads every numeric entry of /proc. Processes that vanish while being read are
// skipped.
func listProcesses() ([]Process, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("read /proc: %w", err)
	}
	out := make([]Process, 0, len(ents))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		p, err := processInfo(pid)
		if err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// processInfo reads /proc/<pid>/stat (ppid, state, start time) and /proc/<pid>/cmdline (argv).
func processInfo(pid int) (Process, error) {
	dir := "/proc/" + strconv.Itoa(pid)
	stat, err := os.ReadFile(dir + "/stat")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return Process{}, fmt.Errorf("pid %d: %w", pid, errNotFound)
		}
		return Process{}, err
	}
	p, err := parseStat(stat)
	if err != nil {
		return Process{}, fmt.Errorf("pid %d: %w", pid, err)
	}
	p.PID = pid
	// cmdline is empty for kernel threads and zombies, and unreadable only in unusual setups
	// (hidepid). Either way the process is still listed, just without argv.
	if raw, err := os.ReadFile(dir + "/cmdline"); err == nil && len(raw) > 0 {
		p.Args = splitNUL(raw)
		p.Cmdline = joinArgs(p.Args)
	}
	// The exe link is readable only for our own processes (or as root). After an in-place
	// browser update the kernel appends " (deleted)".
	if exe, err := os.Readlink(dir + "/exe"); err == nil {
		p.Exe = strings.TrimSuffix(exe, " (deleted)")
	}
	return p, nil
}

// parseStat parses /proc/<pid>/stat. The command name (field 2) is in parentheses and may itself
// contain spaces and parentheses, so fields are counted from the last ')'.
func parseStat(b []byte) (Process, error) {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return Process{}, errors.New("malformed stat")
	}
	f := strings.Fields(string(b[i+1:]))
	// f[0] = state (field 3), f[1] = ppid (field 4), f[19] = starttime (field 22).
	if len(f) < 20 {
		return Process{}, errors.New("short stat")
	}
	ppid, err := strconv.Atoi(f[1])
	if err != nil {
		return Process{}, fmt.Errorf("stat ppid: %w", err)
	}
	start, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return Process{}, fmt.Errorf("stat starttime: %w", err)
	}
	return Process{PPID: ppid, Start: start, Zombie: f[0] == "Z" || f[0] == "X"}, nil
}

func splitNUL(raw []byte) []string {
	raw = bytes.TrimRight(raw, "\x00")
	parts := bytes.Split(raw, []byte{0})
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = string(p)
	}
	return out
}
