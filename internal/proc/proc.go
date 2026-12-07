// Package proc inspects and ends browser processes by the user-data-dir they were started with.
//
// It provides the primitives the browser supervisor and the profile manager build on: a process
// listing (Linux reads /proc, macOS asks the kernel through sysctl and falls back to `ps -axww`),
// descendant lookup, KillByUserDataDir, Chrome's Singleton* lock inspection and cleanup, and run
// records that let a restarted daemon find browsers it started earlier.
//
// Safety rules every function here follows:
//   - A user-data-dir matches only exactly (raw, cleaned or symlink-resolved form, optional trailing
//     slash). A directory that merely shares a prefix never matches.
//   - Before any signal the pid is checked again against the identity recorded when it was found
//     (start time and command line), so a pid the OS has reused for another program is never signalled.
//   - pid 0, pid 1, the current process and its parent are never signalled.
package proc

import (
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/sahilparekh/reya-browser/internal/winpath"
)

// onWindows: paths there are case-insensitive, use either separator, and Chrome there takes switches
// in any letter case and with a "/" prefix too.
var onWindows = runtime.GOOS == "windows"

// trimSep removes trailing path separators.
func trimSep(s string) string {
	if onWindows {
		return strings.TrimRight(s, `/\`)
	}
	return strings.TrimRight(s, "/")
}

// sameSpelling compares two path spellings as the file system does.
func sameSpelling(a, b string) bool {
	if onWindows {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// cutSwitch returns the value of arg when it is the switch with prefix pre.
func cutSwitch(arg, pre string) (string, bool) {
	if onWindows {
		if len(arg) >= len(pre) && strings.EqualFold(arg[:len(pre)], pre) {
			return arg[len(pre):], true
		}
		return "", false
	}
	return strings.CutPrefix(arg, pre)
}

// Process is one entry of the process table.
type Process struct {
	PID  int
	PPID int
	// Args is the exact argv when the OS exposes it (Linux /proc, macOS sysctl). It is nil when
	// only the joined command line is known (the `ps` fallback, or another user's process).
	Args []string
	// Cmdline is the command line as one string: Args joined by spaces, or the raw `ps` column.
	Cmdline string
	// Exe is the absolute path of the running executable as the kernel reports it (Linux
	// /proc/<pid>/exe, macOS kern.procargs2). Empty when unknown.
	Exe string
	// Start identifies the process instance: an opaque, OS-specific start-time value. Two processes
	// with the same PID but different Start values are different processes. 0 means unknown.
	Start uint64
	// Zombie is true when the process has exited but has not been reaped by its parent yet.
	Zombie bool
	// Exiting is true, on Windows only, for a process whose exit code is set but whose
	// termination has not finished (its handle is not signalled yet): it runs no code any more,
	// but the kernel has not finished tearing it down, and until it has, the process may still
	// hold files open. It is never set together with Zombie, and signalling it changes nothing.
	Exiting bool
}

// errNotFound reports that a pid does not exist (any more).
var errNotFound = errors.New("process not found")

// IsNotFound reports whether err means the process does not exist.
func IsNotFound(err error) bool { return errors.Is(err, errNotFound) }

// system is the OS boundary. Tests wrap it to simulate races such as pid reuse.
type system interface {
	list() ([]Process, error)
	info(pid int) (Process, error)
	// signal sends sig to pid. start is the identity recorded when pid was found (Process.Start);
	// where the OS allows it (Windows), the signal goes to the process only if it still matches.
	signal(pid int, start uint64, sig syscall.Signal) error
}

// osSys is the real operating system.
type osSys struct{}

func (osSys) list() ([]Process, error)      { return listProcesses() }
func (osSys) info(pid int) (Process, error) { return processInfo(pid) }
func (osSys) signal(pid int, start uint64, sig syscall.Signal) error {
	return sendSignal(pid, start, sig)
}

// List returns a snapshot of the process table. Entries the caller may not read (another user's
// argv) are still listed, with Args nil.
func List() ([]Process, error) { return listProcesses() }

// Info returns the current state of a single process. It returns an error for which IsNotFound is
// true when the pid does not exist.
func Info(pid int) (Process, error) { return processInfo(pid) }

// Descendants returns every process in procs whose parent chain leads to one of roots. The roots
// themselves are not included. The result is ordered breadth-first (children before grandchildren).
func Descendants(procs []Process, roots ...int) []Process {
	children := make(map[int][]Process, len(procs))
	for _, p := range procs {
		if p.PID == p.PPID { // pid 0 on some systems lists itself as its own parent
			continue
		}
		children[p.PPID] = append(children[p.PPID], p)
	}
	seen := make(map[int]bool, len(roots))
	for _, r := range roots {
		seen[r] = true
	}
	var out []Process
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, c := range children[pid] {
			if seen[c.PID] {
				continue
			}
			seen[c.PID] = true
			out = append(out, c)
			queue = append(queue, c.PID)
		}
	}
	return out
}

// DirMatcher decides whether a process was started with a given --user-data-dir.
// Build one with NewDirMatcher.
type DirMatcher struct {
	forms []string // accepted directory spellings, without trailing slash
	real  string   // symlink-resolved directory, "" if it could not be resolved
	// resolved keeps, for this matcher's life, what other processes' directory spellings resolve
	// to. Resolving walks the file system one component at a time (on Windows it also looks up
	// each component's long name), and a sweep matches every browser process on the machine many
	// times a second: each spelling is resolved once. Nil (a zero DirMatcher) resolves each time.
	resolved *resolveCache
}

// resolveCache maps a path to its symlink-resolved, cleaned form ("" when it could not be
// resolved).
type resolveCache struct {
	mu sync.Mutex
	m  map[string]string
}

// resolve returns v resolved and cleaned, or "" when it cannot be resolved.
func (m DirMatcher) resolve(v string) string {
	if m.resolved != nil {
		m.resolved.mu.Lock()
		r, ok := m.resolved.m[v]
		m.resolved.mu.Unlock()
		if ok {
			return r
		}
	}
	r := ""
	if real, err := filepath.EvalSymlinks(v); err == nil {
		r = filepath.Clean(real)
	}
	if m.resolved != nil {
		m.resolved.mu.Lock()
		if len(m.resolved.m) >= 1024 {
			clear(m.resolved.m)
		}
		m.resolved.m[v] = r
		m.resolved.mu.Unlock()
	}
	return r
}

// NewDirMatcher returns a matcher for dir. It accepts the raw spelling, the cleaned path, and the
// symlink-resolved path (macOS temp dirs live under /var, which resolves to /private/var), each
// with or without a trailing slash. With exact argv it also resolves the process's own spelling,
// so a browser started through a symlinked path matches too.
func NewDirMatcher(dir string) DirMatcher {
	var forms []string
	var resolved string
	add := func(s string) {
		s = trimSep(s)
		if s == "" || slices.ContainsFunc(forms, func(f string) bool { return sameSpelling(f, s) }) {
			return
		}
		forms = append(forms, s)
	}
	add(dir)
	add(filepath.Clean(dir))
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		resolved = filepath.Clean(real)
		add(resolved)
	}
	if resolved == "/" || (onWindows && trimSep(resolved) == filepath.VolumeName(resolved)) { // a root is never a profile; it must match nothing
		resolved = ""
	}
	return DirMatcher{forms: forms, real: resolved, resolved: &resolveCache{m: map[string]string{}}}
}

// switchPrefixes are the spellings Chrome accepts for the switch (Windows adds "/").
var switchPrefixes = func() []string {
	if onWindows {
		return []string{"--user-data-dir=", "-user-data-dir=", "/user-data-dir="}
	}
	return []string{"--user-data-dir=", "-user-data-dir="}
}()

// MatchArg reports whether a single argv element is a --user-data-dir switch naming the directory.
func (m DirMatcher) MatchArg(arg string) bool {
	for _, pre := range switchPrefixes {
		v, ok := cutSwitch(arg, pre)
		if !ok {
			continue
		}
		v = trimSep(v)
		if slices.ContainsFunc(m.forms, func(f string) bool { return sameSpelling(f, v) }) {
			return true
		}
		// v comes from another process's command line: on Windows a UNC or device path is never
		// resolved (that would connect to the host or device it names), and so never matches.
		if m.real != "" && filepath.IsAbs(v) && winpath.Guard(v) == nil {
			if r := m.resolve(v); r != "" && sameSpelling(r, m.real) {
				return true
			}
		}
	}
	return false
}

// Match reports whether p was started with the directory. With exact argv it compares whole
// arguments (argv[0] is skipped). With only a joined command line (the `ps` fallback) it looks for
// " --user-data-dir=<dir>" followed by a space or the end of the line, so a directory that is a
// string prefix of another (work vs work2) never matches.
func (m DirMatcher) Match(p Process) bool {
	if p.Args != nil {
		for _, a := range p.Args[min(1, len(p.Args)):] {
			if m.MatchArg(a) {
				return true
			}
		}
		return false
	}
	return m.matchCmdline(p.Cmdline)
}

func (m DirMatcher) matchCmdline(cmd string) bool {
	for _, pre := range switchPrefixes {
		for _, form := range m.forms {
			for _, suffix := range []string{"", "/"} {
				needle := " " + pre + form + suffix
				rest := cmd
				for {
					i := strings.Index(rest, needle)
					if i < 0 {
						break
					}
					after := rest[i+len(needle):]
					if after == "" || after[0] == ' ' {
						return true
					}
					rest = rest[i+1:]
				}
			}
		}
	}
	return false
}

// sameInstance reports whether cur is still the same process instance as snap. When both start
// times are known they decide: a pid cannot be reused with the same start time, while a live
// process may legitimately rewrite its argv (Chrome's helpers retitle themselves on Linux). Only
// when a start time is unknown is the command line compared instead.
func sameInstance(snap, cur Process) bool {
	if snap.PID != cur.PID {
		return false
	}
	if snap.Start != 0 && cur.Start != 0 {
		return snap.Start == cur.Start
	}
	if snap.Args != nil && cur.Args != nil {
		return slices.Equal(snap.Args, cur.Args)
	}
	return snap.Cmdline == cur.Cmdline
}

// exePaths returns the executable spellings known for p: the kernel-reported path, else an
// absolute argv[0].
func exePaths(p Process) []string {
	if p.Exe != "" {
		return []string{p.Exe}
	}
	if len(p.Args) > 0 && filepath.IsAbs(p.Args[0]) {
		return []string{p.Args[0]}
	}
	return nil
}

// exeMatches reports whether p runs one of exes (absolute paths), comparing cleaned and
// symlink-resolved spellings.
func exeMatches(p Process, exes []string) bool {
	for _, have := range exePaths(p) {
		for _, want := range exes {
			if samePath(have, want) {
				return true
			}
		}
	}
	return false
}

func samePath(a, b string) bool {
	if sameSpelling(filepath.Clean(a), filepath.Clean(b)) {
		return true
	}
	if winpath.Guard(a) != nil || winpath.Guard(b) != nil {
		return false // an argv[0] from another process naming a share or device is never resolved
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && sameSpelling(ra, rb)
}

// browserNames are lower-case fragments of Chromium-family executable names.
var browserNames = []string{"chrome", "chromium", "msedge", "microsoft edge", "brave", "vivaldi", "opera", "cloakbrowser"}

// looksLikeBrowser reports whether p's executable name suggests a Chromium-family browser.
func looksLikeBrowser(p Process) bool {
	var names []string
	for _, e := range exePaths(p) {
		names = append(names, filepath.Base(e))
	}
	if len(p.Args) > 0 {
		names = append(names, filepath.Base(p.Args[0]))
	}
	if p.Args == nil && p.Cmdline != "" {
		names = append(names, p.Cmdline) // ps fallback: argv[0] is the start of the line
	}
	for _, n := range names {
		n = strings.ToLower(n)
		for _, b := range browserNames {
			if strings.Contains(n, b) {
				return true
			}
		}
	}
	return false
}

func joinArgs(args []string) string { return strings.Join(args, " ") }
