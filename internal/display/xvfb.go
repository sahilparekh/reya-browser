package display

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sahilparekh/reya-browser/internal/action"
	"github.com/sahilparekh/reya-browser/internal/launcher"
	"github.com/sahilparekh/reya-browser/internal/proc"
)

// Size is a display size in pixels.
type Size struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Limits of a display size.
const (
	MinWidth, MinHeight = 640, 480
	MaxWidth, MaxHeight = 8192, 8192
)

// DefaultSize is the size of a virtual display when neither the configuration nor the
// session's persona gives one.
var DefaultSize = Size{Width: 1920, Height: 1080}

// DefaultDepth is the colour depth of a virtual display.
const DefaultDepth = 24

func (s Size) String() string { return fmt.Sprintf("%dx%d", s.Width, s.Height) }

// Valid reports whether s is within the limits.
func (s Size) Valid() bool {
	return s.Width >= MinWidth && s.Height >= MinHeight && s.Width <= MaxWidth && s.Height <= MaxHeight
}

// ParseSize reads "WIDTHxHEIGHT".
func ParseSize(v string) (Size, error) {
	w, h, ok := strings.Cut(strings.ToLower(strings.TrimSpace(v)), "x")
	if ok {
		wi, err1 := strconv.Atoi(w)
		hi, err2 := strconv.Atoi(h)
		if err1 == nil && err2 == nil {
			s := Size{Width: wi, Height: hi}
			if s.Valid() {
				return s, nil
			}
			return Size{}, fmt.Errorf("%q is outside %dx%d to %dx%d", v, MinWidth, MinHeight, MaxWidth, MaxHeight)
		}
	}
	return Size{}, fmt.Errorf("%q is not a size such as 1920x1080", v)
}

// instance is one Xvfb server.
type instance struct {
	m       *Manager
	dir     string // private directory: Xauthority file and record
	auth    string // Xauthority path
	cookie  []byte
	num     int
	name    string // ":N"
	size    Size
	depth   int
	key     string // sharing key; "" for a display of one session
	exe     string
	started time.Time

	cmd       *exec.Cmd
	pid       int
	procStart uint64
	stderr    *tail

	recMu sync.Mutex // serializes writes of its record

	mu       sync.Mutex
	exited   bool // the server has exited (it may not be reaped yet)
	stopping bool
	ready    bool  // its start completed and it was handed out
	dead     bool  // gone: crashed, or stopped
	err      error // why it is dead
	refs     int
	sessions map[string]int
	done     chan struct{} // closed once the server is reaped
	settled  chan struct{} // closed once its end has been handled (see Manager.exited)
	lost     chan struct{} // closed when the server ends without being asked to
}

// tail keeps the last bytes written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// lastLine is the last non-empty line of the server's output.
func (t *tail) lastLine() string {
	s := t.String()
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// startFailed is the error of a server that did not come up. The cause's text is part of the
// message unless why already says it.
func startFailed(why string, err error) error {
	if err != nil && !strings.Contains(why, err.Error()) {
		why += ": " + err.Error()
	}
	return action.Wrap(err, CodeStartFailed, "the virtual display (Xvfb) did not start: "+why,
		"Check the daemon log for Xvfb's output; start the session headless (headless: true) meanwhile.")
}

// startAborted is the error of a start the caller stopped waiting for: it was cancelled, or its
// own deadline passed. It wraps the context's error.
func startAborted(ctx context.Context) error {
	what := "the caller's deadline passed"
	if errors.Is(ctx.Err(), context.Canceled) {
		what = "the call was cancelled"
	}
	return action.Wrap(ctx.Err(), CodeStartAborted, "the virtual display was not started: "+what+" while it was starting",
		"Retry the call; allow the session start more time if it keeps happening.")
}

// maxDisplayNumber is the largest display number accepted from a server.
const maxDisplayNumber = 65535 - 6000

// startInstance starts an Xvfb server and returns once it accepts a connection with its cookie.
func (m *Manager) startInstance(ctx context.Context, exe string, size Size, depth int, key string) (_ *instance, err error) {
	// A caller that gave up does not get a server started for nobody.
	if ctx.Err() != nil {
		return nil, startAborted(ctx)
	}
	if err := ensureDir(m.o.Dir); err != nil {
		return nil, startFailed("the directory of virtual displays cannot be used", err)
	}
	dir, err := os.MkdirTemp(m.o.Dir, "x-")
	if err != nil {
		return nil, startFailed("its directory could not be made", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, startFailed("its directory could not be made private", err)
	}
	in := &instance{m: m, dir: dir, auth: filepath.Join(dir, "Xauthority"), size: size, depth: depth, key: key, exe: exe,
		stderr: &tail{max: 8 << 10}, sessions: map[string]int{}, done: make(chan struct{}), settled: make(chan struct{}), lost: make(chan struct{}), num: -1}
	defer func() {
		if err != nil {
			in.kill()
			in.cleanup()
		}
	}()
	// The record goes first, so a directory is never left without an owner.
	if err := m.writeRecord(in); err != nil {
		return nil, startFailed("its record could not be written", err)
	}
	if in.cookie, err = newCookie(); err != nil {
		return nil, startFailed("no cookie could be made", err)
	}
	if err := writeXauthority(in.auth, cookieEntries(in.cookie, "")); err != nil {
		return nil, startFailed("its Xauthority file could not be written", err)
	}

	ready, readyW, err := os.Pipe()
	if err != nil {
		return nil, startFailed("a pipe could not be made", err)
	}
	defer ready.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		readyW.Close()
		return nil, startFailed("a pipe could not be made", err)
	}
	args := []string{
		"-displayfd", "3", // the server picks a free display number and writes it here once it listens
		"-screen", "0", fmt.Sprintf("%dx%dx%d", size.Width, size.Height, depth),
		"-nolisten", "tcp",
		"-noreset",
		"-auth", in.auth,
	}
	in.cmd = exec.Command(exe, args...)
	in.cmd.Env = append(launcher.InheritedEnv(os.Environ()), m.o.extraEnv...)
	in.cmd.Stdout, in.cmd.Stderr = outW, outW
	in.cmd.ExtraFiles = []*os.File{readyW}
	in.cmd.SysProcAttr = sysProcAttr()
	in.cmd.Dir = dir

	started := make(chan error, 1)
	go in.run(started)
	serr := <-started
	readyW.Close()
	outW.Close()
	if serr != nil {
		outR.Close()
		close(in.done)
		close(in.settled)
		return nil, startFailed(serr.Error(), serr)
	}
	go func() { _, _ = io.Copy(in.stderr, outR); outR.Close() }()
	in.started = time.Now()
	if p, err := proc.Info(in.pid); err == nil {
		in.procStart = p.Start
	}
	m.log.Info("virtual display starting", "pid", in.pid, "size", size.String(), "depth", depth)

	timeout := m.o.StartTimeout
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	num, err := in.readDisplayNumber(ctx, sctx, ready)
	if err != nil {
		return nil, err
	}
	in.mu.Lock()
	in.num, in.name = num, ":"+strconv.Itoa(num)
	in.mu.Unlock()
	if err := writeXauthority(in.auth, cookieEntries(in.cookie, strconv.Itoa(num))); err != nil {
		return nil, startFailed("its Xauthority file could not be written", err)
	}
	if err := in.waitAccepts(ctx, sctx); err != nil {
		return nil, err
	}
	if err := m.writeRecord(in); err != nil {
		return nil, startFailed("its record could not be written", err)
	}
	return in, nil
}

// run starts the server and waits for it on the same goroutine, locked to its thread where the
// parent-death signal needs that.
func (in *instance) run(started chan<- error) {
	if lockThreadForChild {
		goruntime.LockOSThread()
		defer goruntime.UnlockOSThread()
	}
	if err := in.cmd.Start(); err != nil {
		started <- err
		return
	}
	in.pid = in.cmd.Process.Pid
	started <- nil
	// Learn of the exit without reaping, so the process group stays reserved while stop checks
	// exited. Where that is not supported, the group stays signallable until the reap.
	if waitExited(in.pid) == nil {
		in.mu.Lock()
		in.exited = true
		in.mu.Unlock()
	}
	_ = in.cmd.Wait()
	in.mu.Lock()
	in.exited = true
	in.mu.Unlock()
	close(in.done)
	in.m.exited(in)
	close(in.settled)
}

// readDisplayNumber waits for the server to write its display number, a decimal number and a
// newline, on the -displayfd pipe. caller is the caller's context; ctx adds the start timeout.
func (in *instance) readDisplayNumber(caller, ctx context.Context, r *os.File) (int, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(io.LimitReader(r, 32)).ReadString('\n')
		ch <- result{line, err}
	}()
	select {
	case res := <-ch:
		text := strings.TrimSpace(res.line)
		n, err := strconv.Atoi(text)
		if res.err == nil && err == nil && n >= 0 && n <= maxDisplayNumber {
			return n, nil
		}
		if text == "" {
			// Nothing came: the server is exiting, or closed the pipe. Give an exit a moment,
			// for its status and output.
			select {
			case <-in.done:
			case <-time.After(500 * time.Millisecond):
			}
		}
		select {
		case <-in.done:
			why := "it exited before it was ready"
			if l := in.stderr.lastLine(); l != "" {
				why += "; its last output: " + l
			}
			return 0, startFailed(why, in.exitErr())
		default:
		}
		if text == "" {
			return 0, startFailed("it closed its display pipe without writing a display number", nil)
		}
		if len(text) > 24 {
			text = text[:24] + "…"
		}
		return 0, startFailed(fmt.Sprintf("it wrote %q on its display pipe instead of a display number", text), nil)
	case <-ctx.Done():
		_ = r.SetReadDeadline(time.Now()) // ends the reader
		if caller.Err() != nil {
			return 0, startAborted(caller)
		}
		return 0, startFailed(fmt.Sprintf("it did not report a display within %s", in.m.o.StartTimeout), nil)
	}
}

// waitAccepts waits until the server accepts an X connection made with the cookie. caller is the
// caller's context; ctx adds the start timeout.
func (in *instance) waitAccepts(caller, ctx context.Context) error {
	var last error
	for {
		last = in.check(time.Second)
		if last == nil {
			return nil
		}
		select {
		case <-in.done:
			return startFailed("it exited before it accepted a connection", errors.Join(last, in.exitErr()))
		case <-ctx.Done():
			if caller.Err() != nil {
				return startAborted(caller)
			}
			return startFailed(fmt.Sprintf("it did not accept a connection with its cookie within %s", in.m.o.StartTimeout), last)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// socketPath is the server's Unix socket.
func (in *instance) socketPath() string {
	return filepath.Join(in.m.o.x11Dir, "X"+strconv.Itoa(in.num))
}

// check connects to the server with its cookie.
func (in *instance) check(timeout time.Duration) error {
	c, err := net.DialTimeout("unix", in.socketPath(), timeout)
	if err != nil {
		return err
	}
	defer c.Close()
	return xSetup(c, in.cookie, timeout)
}

// exitErr describes how the server ended, once it has been reaped.
func (in *instance) exitErr() error {
	select {
	case <-in.done:
	default:
		return nil
	}
	if st := in.cmd.ProcessState; st != nil {
		return errors.New("Xvfb " + st.String())
	}
	return nil
}

// signal sends sig to the server's process group while the server has not exited, so a reused
// process id is never signalled.
func (in *instance) signal(sig syscall.Signal) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.pid <= 1 || in.exited {
		return
	}
	if err := killGroup(in.pid, sig); err != nil {
		in.m.log.Debug("signalling the virtual display failed", "pid", in.pid, "signal", sig, "err", err)
	}
}

// kill ends the server at once and waits for it.
func (in *instance) kill() {
	if in.cmd == nil || in.cmd.Process == nil {
		return
	}
	in.mu.Lock()
	in.stopping = true
	in.mu.Unlock()
	in.signal(syscall.SIGKILL)
	select {
	case <-in.done:
	case <-time.After(5 * time.Second):
	}
}

// stop ends the server: SIGTERM to its group, then SIGKILL after the grace. It reports whether
// the server is gone.
func (in *instance) stop() bool {
	in.mu.Lock()
	in.stopping = true
	in.mu.Unlock()
	in.signal(syscall.SIGTERM)
	select {
	case <-in.done:
		return true
	case <-time.After(in.m.o.StopGrace):
	}
	in.m.log.Warn("the virtual display did not end on SIGTERM; killing it", "display", in.name, "pid", in.pid)
	in.signal(syscall.SIGKILL)
	select {
	case <-in.done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// cleanup removes the instance directory and, if the server left them, its socket and lock file
// (only when the lock file names this server, which has exited).
func (in *instance) cleanup() {
	in.mu.Lock()
	gone, num := in.exited, in.num
	in.mu.Unlock()
	if gone && in.pid > 0 {
		if num >= 0 {
			removeServerFiles(in.m.o.lockDir, in.m.o.x11Dir, num, in.pid)
		} else {
			// It never said which display it took: look for its lock file.
			locks, _ := filepath.Glob(filepath.Join(in.m.o.lockDir, ".X*-lock"))
			for _, lf := range locks {
				n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(lf), ".X"), "-lock"))
				if err == nil {
					removeServerFiles(in.m.o.lockDir, in.m.o.x11Dir, n, in.pid)
				}
			}
		}
	}
	if err := os.RemoveAll(in.dir); err != nil {
		in.m.log.Warn("could not remove the virtual display's directory", "dir", in.dir, "err", err)
	}
}

// lockFile is the X server lock file of display num.
func lockFile(lockDir string, num int) string {
	return filepath.Join(lockDir, ".X"+strconv.Itoa(num)+"-lock")
}

// lockPID reads the pid an X server lock file names.
func lockPID(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return n, err == nil && n > 0
}

// removeServerFiles removes the lock file and socket of display num when the lock file names
// pid. The caller has made sure pid is no longer running.
func removeServerFiles(lockDir, x11Dir string, num, pid int) {
	lf := lockFile(lockDir, num)
	if owner, ok := lockPID(lf); !ok || owner != pid {
		return
	}
	_ = os.Remove(filepath.Join(x11Dir, "X"+strconv.Itoa(num)))
	_ = os.Remove(lf)
}
