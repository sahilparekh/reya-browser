package display

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/proc"
)

// recordFile is the name of an instance's record in its directory.
const recordFile = "instance.json"

// record describes one virtual display, in its directory. It is written when the directory is
// made (owner only), again once the server runs, and whenever its sessions change.
type record struct {
	Display    string    `json:"display,omitempty"`
	Number     int       `json:"number"`
	PID        int       `json:"pid,omitempty"`
	ProcStart  uint64    `json:"proc_start,omitempty"` // proc.Process.Start of PID; guards against pid reuse
	Exe        string    `json:"exe,omitempty"`
	Auth       string    `json:"xauthority"`
	Size       string    `json:"size"`
	Depth      int       `json:"depth"`
	Shared     bool      `json:"shared"`
	Sessions   []string  `json:"sessions"`
	OwnerPID   int       `json:"owner_pid"`
	OwnerStart uint64    `json:"owner_start,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
}

// Status describes a live virtual display.
type Status struct {
	Display   string    `json:"display"`
	PID       int       `json:"pid"`
	Size      string    `json:"size"`
	Depth     int       `json:"depth"`
	Shared    bool      `json:"shared"`
	Sessions  []string  `json:"sessions"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

// self is this process's pid and start time, recorded as the owner of its displays.
var self = func() (int, uint64) {
	pid := os.Getpid()
	p, err := proc.Info(pid)
	if err != nil {
		return pid, 0
	}
	return pid, p.Start
}

func (m *Manager) recordOf(in *instance) record {
	in.mu.Lock()
	sessions := sortedSessions(in.sessions)
	in.mu.Unlock()
	pid, start := self()
	return record{Display: in.name, Number: in.num, PID: in.pid, ProcStart: in.procStart, Exe: in.exe, Auth: in.auth,
		Size: in.size.String(), Depth: in.depth, Shared: in.key != "", Sessions: sessions,
		OwnerPID: pid, OwnerStart: start, StartedAt: in.started}
}

// writeRecord writes the instance's record atomically, mode 0600. Writes of one display are
// serialized, so an older state never replaces a newer one.
func (m *Manager) writeRecord(in *instance) error {
	in.recMu.Lock()
	defer in.recMu.Unlock()
	data, err := json.MarshalIndent(m.recordOf(in), "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(in.dir, ".record-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op after the rename
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(in.dir, recordFile))
}

// saveRecord is writeRecord for a running display; a failure is only logged.
func (m *Manager) saveRecord(in *instance) {
	if err := m.writeRecord(in); err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.log.Warn("could not update the virtual display's record", "display", in.name, "err", err)
	}
}

// ensureDir makes dir, mode 0700, or checks the one there: a directory of ours, not a link, with
// its mode tightened to 0700.
func ensureDir(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link", dir)
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case !ownedByUs(fi):
		return fmt.Errorf("%s belongs to another user", dir)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("tightening the mode of %s: %w", dir, err)
		}
	}
	return nil
}

// readRecords returns the instance directories under dir with their records; a directory whose
// record cannot be read has a nil record.
func readRecords(dir string) (map[string]*record, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]*record{}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "x-") {
			continue
		}
		sub := filepath.Join(dir, e.Name())
		out[sub] = nil
		b, err := os.ReadFile(filepath.Join(sub, recordFile))
		if err != nil {
			continue
		}
		var r record
		if json.Unmarshal(b, &r) == nil {
			out[sub] = &r
		}
	}
	return out, nil
}

// ownerAlive reports whether the process that recorded r still runs.
func ownerAlive(r *record) bool {
	if r.OwnerPID <= 0 {
		return false
	}
	p, err := proc.Info(r.OwnerPID)
	if err != nil || p.Zombie {
		return false
	}
	return r.OwnerStart == 0 || p.Start == 0 || p.Start == r.OwnerStart
}

// verifiedServer reports whether r's pid is still the Xvfb it recorded: the same start time, the
// recorded executable and its own Xauthority file on the command line. Anything that cannot be
// checked counts as not verified.
func verifiedServer(r *record) bool {
	if r.PID <= 1 || r.ProcStart == 0 || r.Exe == "" || r.Auth == "" {
		return false
	}
	p, err := proc.Info(r.PID)
	if err != nil || p.Zombie || p.Start != r.ProcStart {
		return false
	}
	exe := p.Exe
	if exe == "" && len(p.Args) > 0 {
		exe = p.Args[0]
	}
	if !samePath(exe, r.Exe) {
		return false
	}
	i := slices.Index(p.Args, "-auth")
	return i >= 0 && i+1 < len(p.Args) && p.Args[i+1] == r.Auth
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// orphanAge is how old a directory without a readable record must be before it is removed: a
// live process writes the record right after making the directory.
const orphanAge = time.Minute

// reap ends the virtual displays under dir whose owner is gone, and removes their directories.
// A server is signalled only when verifiedServer says it is the recorded one. It returns how many
// servers it ended.
func reap(dir, lockDir, x11Dir string, grace time.Duration, log *slog.Logger) (int, error) {
	recs, err := readRecords(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for sub, r := range recs {
		if r == nil {
			if fi, err := os.Stat(sub); err == nil && time.Since(fi.ModTime()) > orphanAge {
				_ = os.RemoveAll(sub)
			}
			continue
		}
		if ownerAlive(r) {
			continue // another process's display, in use
		}
		gone := true
		if verifiedServer(r) {
			log.Info("ending a virtual display left by an earlier run", "display", r.Display, "pid", r.PID)
			gone = endServer(r, grace)
			if gone {
				n++
			}
		} else if p, err := proc.Info(r.PID); r.PID > 0 && err == nil && !p.Zombie {
			// Something else runs under that pid now: it is left alone, with its files.
			gone = false
		}
		if gone && r.PID > 0 && r.Display != "" {
			removeServerFiles(lockDir, x11Dir, r.Number, r.PID)
		}
		if err := os.RemoveAll(sub); err != nil {
			log.Warn("could not remove a virtual display's directory", "dir", sub, "err", err)
		}
	}
	return n, nil
}

// endServer sends SIGTERM, then SIGKILL, to a verified server (its whole group when it leads
// one), checking it again before each signal, and reports whether it is gone.
func endServer(r *record, grace time.Duration) bool {
	for _, step := range []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGTERM, grace}, {syscall.SIGKILL, 5 * time.Second}} {
		if !verifiedServer(r) {
			return true
		}
		if pg, err := groupOf(r.PID); err == nil && pg == r.PID {
			_ = killGroup(r.PID, step.sig)
		} else {
			_ = killPID(r.PID, step.sig)
		}
		deadline := time.Now().Add(step.wait)
		for time.Now().Before(deadline) {
			if p, err := proc.Info(r.PID); err != nil || p.Zombie || p.Start != r.ProcStart {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return !verifiedServer(r)
}

// ReadStatus lists the live virtual displays recorded under dir (see Dir): those whose owner
// runs and whose server is verified. It changes nothing.
func ReadStatus(dir string) ([]Status, error) {
	recs, err := readRecords(dir)
	if err != nil {
		return nil, fmt.Errorf("reading the virtual displays: %w", err)
	}
	var out []Status
	for _, r := range recs {
		if r == nil || r.Display == "" || !ownerAlive(r) || !verifiedServer(r) {
			continue
		}
		out = append(out, Status{Display: r.Display, PID: r.PID, Size: r.Size, Depth: r.Depth, Shared: r.Shared,
			Sessions: r.Sessions, StartedAt: r.StartedAt})
	}
	sortStatus(out)
	return out, nil
}
