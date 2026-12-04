package proc

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// parsePS parses the output of `ps -o pid=,ppid=,command=`: two right-aligned numbers, then the
// command line up to the end of the line. The command keeps its inner spacing, because a
// user-data-dir may contain spaces (macOS "Application Support").
func parsePS(out []byte) ([]Process, error) {
	var procs []Process
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024) // -ww lines can be very long
	for sc.Scan() {
		line := strings.TrimLeft(sc.Text(), " \t")
		if line == "" {
			continue
		}
		pidStr, rest, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		rest = strings.TrimLeft(rest, " \t")
		ppidStr, cmd, _ := strings.Cut(rest, " ")
		pid, err1 := strconv.Atoi(pidStr)
		ppid, err2 := strconv.Atoi(ppidStr)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("ps: unexpected line %q", truncate(line, 80))
		}
		cmd = strings.TrimLeft(cmd, " \t")
		cmd = strings.TrimRight(cmd, " \t\r")
		procs = append(procs, Process{PID: pid, PPID: ppid, Cmdline: cmd})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	return procs, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
